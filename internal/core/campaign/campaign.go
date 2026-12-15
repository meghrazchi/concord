// Package campaign is the marketing campaign use case (PLAN.md Phase 6):
// a campaign sends one marketing template to an audience, now or at a time.
//
// A campaign is a draft until it is scheduled. Its send time is a one-off
// schedule (internal/core/schedule): concord-scheduler claims it under a
// fencing token and the run calls FanOut, so a campaign has no timing or
// fencing of its own. Pausing, resuming and canceling a campaign pause,
// resume and cancel that schedule, which fences out a run in flight.
//
// Fan-out resolves the audience when the run starts (the static members, or
// the contacts a segment selects) and walks it in batches of
// model.CampaignBatchSize, newest contact first. Per contact:
//
//   - subscribed contacts are sent to; pending ones (double opt-in not
//     confirmed) are skipped; unsubscribed, bounced and complained ones are
//     counted as suppressed;
//   - the message goes through message.Service.SendScheduled on the marketing
//     stream, the normal send path with every policy gate, the suppression
//     check, and the marketing lane of the fair-share queue; the contact's
//     attributes are the template's Liquid variables, over the campaign's;
//   - RFC 8058 List-Unsubscribe headers are added at delivery to every
//     marketing message without its own (internal/core/delivery), and the
//     compliance gate refuses a marketing message that would have none.
//
// Idempotency and resumption. The idempotency key of a message is derived
// from the campaign and the contact, so sending it twice replays the first
// acceptance. A batch is recorded once (campaign_recipients is keyed by
// campaign and contact) together with the cursor and the counters, in one
// transaction. A run that crashed anywhere therefore continues at the last
// recorded cursor without sending twice and without counting twice.
//
// Backpressure is not a verdict on a contact: when the send path answers
// QUOTA_EXCEEDED, RATE_LIMITED or SENDING_PAUSED the campaign pauses with
// that reason and keeps its place; resuming continues. A reason that
// condemns the whole campaign (a template that is gone, an unverified
// domain, content the gates refuse) repeating for several contacts in a row
// fails the campaign.
//
// Nothing here logs or measures an address, an attribute or a message.
package campaign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/schedule"
)

// Idempotency operation and audit actions.
const (
	OperationCreate = "campaign.create"
	ActionCreate    = "campaign.create"
	ActionUpdate    = "campaign.update"
	ActionSchedule  = "campaign.schedule"
	ActionPause     = "campaign.pause"
	ActionResume    = "campaign.resume"
	ActionCancel    = "campaign.cancel"
	ActionComplete  = "campaign.complete"
)

// serviceName is the audit actor of a fan-out.
const serviceName = "scheduler"

// Sender sends the message of one recipient (*message.Service).
type Sender interface {
	// SendScheduled runs the normal send path for principal.
	SendScheduled(ctx context.Context, principal model.Principal, req *message.SendRequest) (message.Result, error)
}

// TemplateChecker checks that a template can be sent on a stream
// (*template.Service).
type TemplateChecker interface {
	// CheckPublished returns nil when template slug of orgID has a published
	// version that fits stream. Errors are rejections with
	// TEMPLATE_NOT_FOUND or TEMPLATE_INVALID.
	CheckPublished(ctx context.Context, orgID model.OrgID, stream model.Stream, slug string) error
}

// Scheduler is the schedule use case a campaign's send time is
// (*schedule.Service).
type Scheduler interface {
	// ScheduleCampaign stores, in tx, the one-off schedule that runs the
	// campaign at runAt (zero: now).
	ScheduleCampaign(ctx context.Context, tx ports.Stores, principal model.Principal, domain *model.Domain,
		id model.CampaignID, from string, runAt time.Time) (model.Schedule, error)
	// PauseCampaignRun, ResumeCampaignRun and CancelCampaignRun change the
	// status of a campaign's schedule; a run in flight is fenced out.
	PauseCampaignRun(ctx context.Context, principal model.Principal, scheduleID string) (model.Schedule, error)
	ResumeCampaignRun(ctx context.Context, principal model.Principal, scheduleID string) (model.Schedule, error)
	CancelCampaignRun(ctx context.Context, principal model.Principal, scheduleID string) (model.Schedule, error)
}

// Deps are the dependencies of Service; all but Meter are required.
type Deps struct {
	// Campaigns, Contacts, Schedules and Domains are the stores read
	// outside a transaction; writes go through the stores of Tx.
	Campaigns ports.CampaignStore
	Contacts  ports.ContactStore
	Schedules ports.ScheduleStore
	Domains   ports.DomainStore
	// Tx runs writes atomically with their audit events.
	Tx ports.Transactor
	// Idempotency reserves the idempotency keys of Create.
	Idempotency ports.IdempotencyStore
	// Sender sends the message of each contact.
	Sender Sender
	// Templates checks the template of a draft.
	Templates TemplateChecker
	// Scheduler owns the send time of a campaign.
	Scheduler Scheduler
	// IDs generates campaign IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Audit records creates, changes and completions.
	Audit *audit.Recorder
	// Logger receives operational logs (never addresses or attributes).
	Logger *slog.Logger
	// Meter creates the instruments; nil records nothing.
	Meter metric.Meter
}

// complete reports whether every required dependency is set.
func (d *Deps) complete() bool {
	stores := d.Campaigns != nil && d.Contacts != nil && d.Schedules != nil && d.Domains != nil && d.Tx != nil && d.Idempotency != nil
	services := d.Sender != nil && d.Templates != nil && d.Scheduler != nil
	support := d.IDs != nil && d.Clock != nil && d.Audit != nil && d.Logger != nil
	return stores && services && support
}

// Service implements the CampaignService use cases and runs the fan-out of
// campaign schedules. It is safe for concurrent use.
type Service struct {
	d       Deps
	once    audit.Idempotent
	metrics metrics
}

var _ schedule.CampaignRunner = (*Service)(nil)

// New validates deps and returns the service.
func New(deps Deps) (*Service, error) {
	if !deps.complete() {
		return nil, errors.New("campaign: every dependency except Meter is required")
	}
	if deps.Meter == nil {
		deps.Meter = noop.NewMeterProvider().Meter("campaign")
	}
	instruments, err := newMetrics(deps.Meter)
	if err != nil {
		return nil, err
	}
	return &Service{d: deps, once: audit.Idempotent{Store: deps.Idempotency, Tx: deps.Tx, Clock: deps.Clock}, metrics: instruments}, nil
}

// requireDraft allows campaign:write and, for agents, campaign:draft: both
// create and edit drafts; neither sends.
func requireDraft(principal model.Principal) error {
	if principal.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !principal.HasScope(model.ScopeCampaignWrite) && !principal.HasScope(model.ScopeCampaignDraft) {
		return model.ErrPermissionDenied
	}
	return nil
}

// requireSend allows only campaign:write together with send:mkt: scheduling,
// pausing, resuming and canceling decide whether marketing mail goes out.
func requireSend(principal model.Principal) error {
	if principal.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !principal.HasAllScopes(model.ScopeCampaignWrite, model.ScopeSendMkt) {
		return model.ErrPermissionDenied
	}
	return nil
}

func requireRead(principal model.Principal) error {
	if principal.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !principal.HasScope(model.ScopeCampaignRead) {
		return model.ErrPermissionDenied
	}
	return nil
}

// CreateInput describes a campaign draft.
type CreateInput struct {
	// Name labels the campaign.
	Name string
	// DomainID is the sending domain.
	DomainID string
	// AudienceID is the audience the campaign goes to.
	AudienceID string
	// TemplateSlug names a published marketing template.
	TemplateSlug string
	// From is the sender, "Name <user@domain>", on the domain.
	From string
	// Variables are template variables shared by every recipient.
	Variables map[string]any
	// IdempotencyKey makes retries return the same campaign.
	IdempotencyKey string
}

// draftFields are the validated, editable parts of a campaign.
type draftFields struct {
	name         string
	domain       model.Domain
	audienceID   model.AudienceID
	templateSlug string
	from         string
	variables    map[string]any
}

// checkDraft validates what a draft needs: a name, variables within limits,
// a sender on a verified domain of the organization, an audience of the
// organization and a published marketing template. The draft only needs the
// template to exist; the contacts supply the rest of its variables.
func (s *Service) checkDraft(ctx context.Context, principal model.Principal, in *CreateInput) (draftFields, error) {
	if err := model.ValidateCampaignName(in.Name); err != nil {
		return draftFields{}, fmt.Errorf("campaign: %w", err)
	}
	if err := model.ValidateCampaignVariables(in.Variables); err != nil {
		return draftFields{}, fmt.Errorf("campaign: %w", err)
	}
	domainID, err := model.ParseDomainID(in.DomainID)
	if err != nil {
		return draftFields{}, fmt.Errorf("campaign: %w", err)
	}
	audienceID, err := model.ParseAudienceID(in.AudienceID)
	if err != nil {
		return draftFields{}, fmt.Errorf("campaign: %w", err)
	}
	domain, err := s.d.Domains.GetDomain(ctx, principal.OrgID, domainID)
	if err != nil {
		return draftFields{}, fmt.Errorf("campaign: domain: %w", err)
	}
	from := strings.TrimSpace(in.From)
	if err := schedule.CheckSender(principal, &domain, from); err != nil {
		return draftFields{}, err //nolint:wrapcheck // rejections are returned as is
	}
	if _, err := s.d.Contacts.GetAudience(ctx, principal.OrgID, audienceID); err != nil {
		return draftFields{}, fmt.Errorf("campaign: audience: %w", err)
	}
	slug := strings.ToLower(strings.TrimSpace(in.TemplateSlug))
	if slug == "" {
		return draftFields{}, model.Invalid("template_slug", "is required")
	}
	if err := s.d.Templates.CheckPublished(ctx, principal.OrgID, model.StreamMarketing, slug); err != nil {
		return draftFields{}, fmt.Errorf("campaign: template: %w", err)
	}
	return draftFields{name: in.Name, domain: domain, audienceID: audienceID, templateSlug: slug, from: from, variables: in.Variables}, nil
}

// Create stores a campaign draft (campaign:write, or campaign:draft). It
// sends nothing. A replay with the same idempotency key returns the same
// campaign.
func (s *Service) Create(ctx context.Context, principal model.Principal, in CreateInput) (model.Campaign, error) {
	if err := requireDraft(principal); err != nil {
		return model.Campaign{}, err
	}
	fields, err := s.checkDraft(ctx, principal, &in)
	if err != nil {
		return model.Campaign{}, err
	}
	id, err := s.d.IDs.NewUUID()
	if err != nil {
		return model.Campaign{}, fmt.Errorf("campaign: new id: %w", err)
	}
	now := s.d.Clock.Now()
	draft := model.Campaign{
		ID: model.NewCampaignID(id), OrgID: principal.OrgID, DomainID: fields.domain.ID, AudienceID: fields.audienceID,
		Name: fields.name, TemplateSlug: fields.templateSlug, From: fields.from, Variables: fields.variables,
		Status: model.CampaignDraft, CreatedAt: now, UpdatedAt: now,
	}
	hash := audit.RequestHash(principal.ActorID(), in.Name, in.DomainID, in.AudienceID, fields.templateSlug, fields.from, variablesFingerprint(in.Variables))
	out, err := s.once.Run(ctx, principal.OrgID, OperationCreate, in.IdempotencyKey, hash,
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			if err := tx.Campaigns.CreateCampaign(ctx, principal.OrgID, draft); err != nil {
				return "", nil, fmt.Errorf("campaign: create: %w", err)
			}
			if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionCreate}); err != nil {
				return "", nil, err //nolint:wrapcheck // audit errors are already wrapped
			}
			return string(draft.ID), nil, nil
		})
	if err != nil {
		return model.Campaign{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if out.Replayed {
		return s.load(ctx, principal.OrgID, out.ResourceID)
	}
	return draft, nil
}

// UpdateInput changes a draft: a field left empty (Variables: nil) keeps its
// value.
type UpdateInput struct {
	// ID is the campaign.
	ID string
	// Name, DomainID, AudienceID, TemplateSlug and From replace the stored
	// value when not empty.
	Name, DomainID, AudienceID, TemplateSlug, From string
	// Variables replaces the stored variables when not nil.
	Variables map[string]any
}

// Update edits a draft (campaign:write, or campaign:draft). Errors:
// model.ErrCampaignState when the campaign was already scheduled.
func (s *Service) Update(ctx context.Context, principal model.Principal, in UpdateInput) (model.Campaign, error) {
	if err := requireDraft(principal); err != nil {
		return model.Campaign{}, err
	}
	current, err := s.load(ctx, principal.OrgID, in.ID)
	if err != nil {
		return model.Campaign{}, err
	}
	if current.Status != model.CampaignDraft {
		return model.Campaign{}, fmt.Errorf("campaign: update a %s campaign: %w", current.Status, model.ErrCampaignState)
	}
	merged := CreateInput{
		Name: orKeep(in.Name, current.Name), DomainID: orKeep(in.DomainID, string(current.DomainID)),
		AudienceID: orKeep(in.AudienceID, string(current.AudienceID)), TemplateSlug: orKeep(in.TemplateSlug, current.TemplateSlug),
		From: orKeep(in.From, current.From), Variables: current.Variables,
	}
	if in.Variables != nil {
		merged.Variables = in.Variables
	}
	fields, err := s.checkDraft(ctx, principal, &merged)
	if err != nil {
		return model.Campaign{}, err
	}
	update := current
	update.Name, update.DomainID, update.AudienceID = fields.name, fields.domain.ID, fields.audienceID
	update.TemplateSlug, update.From, update.Variables, update.UpdatedAt = fields.templateSlug, fields.from, fields.variables, s.d.Clock.Now()
	var stored model.Campaign
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if stored, err = tx.Campaigns.UpdateDraftCampaign(ctx, principal.OrgID, update); err != nil {
			return fmt.Errorf("campaign: update: %w", err)
		}
		_, err = s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionUpdate})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return model.Campaign{}, fmt.Errorf("campaign: update: %w", err)
	}
	return stored, nil
}

func orKeep(value, kept string) string {
	if value == "" {
		return kept
	}
	return value
}

// Get returns a campaign with its progress (campaign:read).
func (s *Service) Get(ctx context.Context, principal model.Principal, rawID string) (model.Campaign, error) {
	if err := requireRead(principal); err != nil {
		return model.Campaign{}, err
	}
	return s.load(ctx, principal.OrgID, rawID)
}

func (s *Service) load(ctx context.Context, orgID model.OrgID, rawID string) (model.Campaign, error) {
	id, err := model.ParseCampaignID(rawID)
	if err != nil {
		return model.Campaign{}, fmt.Errorf("campaign: %w", err)
	}
	found, err := s.d.Campaigns.GetCampaign(ctx, orgID, id)
	if err != nil {
		return model.Campaign{}, fmt.Errorf("campaign: get: %w", err)
	}
	return found, nil
}

// List returns the caller's campaigns, newest first (campaign:read).
func (s *Service) List(ctx context.Context, principal model.Principal, page model.PageRequest) (model.Page[model.Campaign], error) {
	if err := requireRead(principal); err != nil {
		return model.Page[model.Campaign]{}, err
	}
	out, err := s.d.Campaigns.ListCampaigns(ctx, principal.OrgID, page)
	if err != nil {
		return model.Page[model.Campaign]{}, fmt.Errorf("campaign: list: %w", err)
	}
	return out, nil
}

// variablesFingerprint is a stable text of variables for the request hash
// (encoding/json sorts map keys).
func variablesFingerprint(variables map[string]any) string {
	encoded, err := json.Marshal(variables)
	if err != nil {
		return ""
	}
	return string(encoded)
}
