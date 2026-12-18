// Package schedule is the scheduled-send use case (PLAN.md Phase 6,
// ARCHITECTURE.md section 4.5): tenants create schedules (SchedulesService),
// and concord-scheduler, an adapter without database access, claims the due
// ones and asks the core to run them (SchedulerService).
//
// Kinds. A one_off schedule runs once at an instant. A cron schedule runs at
// every match of a five-field cron expression evaluated on the wall clock of
// its IANA time zone (internal/platform/cronspec fixes what daylight-saving
// changes mean: a time that happens twice runs once, a time that does not
// exist runs just after the gap). A recipient_tz schedule has one local date
// and time and sends each recipient when that wall-clock time arrives in the
// recipient's own zone (from the payload, else the schedule's zone): one slot
// per zone, each sent once.
//
// A run sends the payload through message.Service.SendScheduled, which is the
// normal send path with every policy gate, as a principal bound to the
// schedule's domain. Nothing here bypasses internal/core/policy.
//
// Fencing. ClaimDueSchedules raises the schedule's lease epoch and returns
// it; Execute, Renew and every state change of a run name that epoch and
// the store rejects a stale one (model.ErrLeaseStale, reason LEASE_STALE), so
// a scheduler that stalled past its lease commits nothing. A Valkey lock per
// schedule is the first line of defense (ports.ScheduleLocker); PostgreSQL
// is the authority. A message is never sent twice for one run: its
// idempotency key is derived from the schedule, the due time and the
// recipient, so a run that crashed halfway and is claimed again replays what
// it already sent.
//
// Operators and tenants see no message content, recipient addresses or
// variables in logs or metrics.
package schedule

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/cronspec"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Idempotency operations and audit actions.
const (
	OperationCreate = "schedule.create"
	ActionCreate    = "schedule.create"
	ActionPause     = "schedule.pause"
	ActionResume    = "schedule.resume"
	ActionCancel    = "schedule.cancel"
	ActionRun       = "schedule.run"
)

// Limits and defaults.
const (
	// MaxHorizon is how far ahead a one-off or local time may lie.
	MaxHorizon = 366 * 24 * time.Hour
	// PastGrace is how far in the past a time may be at creation (clock
	// skew and a request in flight); the schedule then runs at once.
	PastGrace = 5 * time.Minute
	// ResumeGrace is how late a paused one-off or recipient_tz schedule may
	// be resumed: past it, its moment is gone and resuming is refused.
	ResumeGrace = time.Hour
	// DefaultLease is the length of a claim.
	DefaultLease = 2 * time.Minute
	// DefaultLockTTL is the time to live of the lock of a running schedule.
	DefaultLockTTL = 30 * time.Second

	// serviceName is the audit actor of a run.
	serviceName = "scheduler"
)

// Sender sends the message of one recipient of a run
// (*message.Service).
type Sender interface {
	// SendScheduled runs the normal send path for principal.
	SendScheduled(ctx context.Context, principal model.Principal, req *message.SendRequest) (message.Result, error)
}

// TemplateChecker checks at creation that the template of a payload could be
// sent (template.Service). Rendering is not its job: a run passes the slug
// and variables to the send path (message.Service), the one place that
// renders.
type TemplateChecker interface {
	// CheckSendable returns nil when template slug of orgID has a published
	// version that fits stream and variables cover it. Errors are
	// rejections with TEMPLATE_NOT_FOUND, TEMPLATE_INVALID or
	// TEMPLATE_VARIABLE_MISSING.
	CheckSendable(ctx context.Context, orgID model.OrgID, stream model.Stream, slug string, variables map[string]any) error
}

// Deps are the dependencies of Service; all but Templates, Locker and Meter
// are required.
type Deps struct {
	// Schedules is the store of schedules and fenced claims.
	Schedules ports.ScheduleStore
	// Domains reads the sending domain.
	Domains ports.DomainStore
	// Tx runs writes atomically with their audit events.
	Tx ports.Transactor
	// Idempotency reserves the idempotency keys of Create.
	Idempotency ports.IdempotencyStore
	// Sender sends the messages of a run.
	Sender Sender
	// Locker is the first line of defense against two runs of one schedule
	// at once; nil runs without it (the lease epoch still decides).
	Locker ports.ScheduleLocker
	// Templates checks template payloads at creation; nil refuses them.
	Templates TemplateChecker
	// IDs generates schedule IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Audit records creates, changes and runs.
	Audit *audit.Recorder
	// Logger receives operational logs (never payloads or addresses).
	Logger *slog.Logger
	// Meter creates the instruments; nil records nothing.
	Meter metric.Meter
	// Lease is the length of a claim (0: DefaultLease).
	Lease time.Duration
	// LockTTL is the time to live of a schedule lock (0: DefaultLockTTL).
	LockTTL time.Duration
}

// Service implements the SchedulesService and SchedulerService use cases. It
// is safe for concurrent use.
type Service struct {
	d       Deps
	once    audit.Idempotent
	metrics metrics
	// campaigns runs campaign schedules (SetCampaignRunner).
	campaigns CampaignRunner
}

// New validates deps and returns the service.
func New(deps Deps) (*Service, error) {
	if deps.Schedules == nil || deps.Domains == nil || deps.Tx == nil || deps.Idempotency == nil || deps.Sender == nil ||
		deps.IDs == nil || deps.Clock == nil || deps.Audit == nil || deps.Logger == nil {
		return nil, errors.New("schedule: every dependency except Templates, Locker and Meter is required")
	}
	if deps.Lease <= 0 {
		deps.Lease = DefaultLease
	}
	if deps.LockTTL <= 0 {
		deps.LockTTL = DefaultLockTTL
	}
	if deps.Meter == nil {
		deps.Meter = noop.NewMeterProvider().Meter("schedule")
	}
	instruments, err := newMetrics(deps.Meter)
	if err != nil {
		return nil, err
	}
	return &Service{d: deps, once: audit.Idempotent{Store: deps.Idempotency, Tx: deps.Tx, Clock: deps.Clock}, metrics: instruments}, nil
}

func requireScope(principal model.Principal, scope model.Scope) error {
	if principal.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !principal.HasScope(scope) {
		return model.ErrPermissionDenied
	}
	return nil
}

// CreateInput describes a schedule to create.
type CreateInput struct {
	// DomainID is the sending domain.
	DomainID string
	// Kind is one_off, cron or recipient_tz.
	Kind model.ScheduleKind
	// RunAt is the instant of a one_off schedule.
	RunAt time.Time
	// CronExpr is the five-field expression of a cron schedule.
	CronExpr string
	// LocalRunAt is the wall-clock date and time of a recipient_tz
	// schedule (only its date and clock fields are read).
	LocalRunAt time.Time
	// Timezone is the IANA zone of the expression and the default zone of
	// recipients ("" is UTC).
	Timezone string
	// Payload is the send each run performs.
	Payload model.SchedulePayload
	// IdempotencyKey makes retries return the same schedule.
	IdempotencyKey string
}

// plan is what a schedule needs at creation: when it first runs and, for
// recipient_tz, its slots.
type plan struct {
	nextRunAt time.Time
	cronExpr  string // canonical form, cron schedules only
	slots     []model.ScheduleSlot
}

// Create stores a schedule for the caller's organization (send:tx: a
// schedule is a send that happens later). The payload, the sender, the
// zones and the timing are validated before anything is stored. A replay
// with the same idempotency key returns the same schedule.
func (s *Service) Create(ctx context.Context, principal model.Principal, in CreateInput) (model.Schedule, error) {
	if err := requireScope(principal, model.ScopeSendTx); err != nil {
		return model.Schedule{}, err
	}
	domainID, err := model.ParseDomainID(in.DomainID)
	if err != nil {
		return model.Schedule{}, fmt.Errorf("schedule: %w", err)
	}
	domain, err := s.d.Domains.GetDomain(ctx, principal.OrgID, domainID)
	if err != nil {
		return model.Schedule{}, fmt.Errorf("schedule: domain: %w", err)
	}
	if err := checkDomain(principal, &domain, in.Payload.From); err != nil {
		return model.Schedule{}, err
	}
	zoneName, zone, err := normalizeZone(in.Timezone)
	if err != nil {
		return model.Schedule{}, err
	}
	payload := in.Payload
	if err := s.checkPayload(ctx, principal.OrgID, in.Kind, &payload); err != nil {
		return model.Schedule{}, err
	}
	now := s.d.Clock.Now()
	planned, err := planCreate(&in, zoneName, zone, &payload, now)
	if err != nil {
		return model.Schedule{}, err
	}
	hash := audit.RequestHash(principal.ActorID(), in.DomainID, string(in.Kind), in.CronExpr, zoneName,
		in.RunAt.UTC().Format(time.RFC3339Nano), in.LocalRunAt.Format("2006-01-02T15:04:05"), fingerprint(&payload))
	var created model.Schedule
	out, err := s.once.Run(ctx, principal.OrgID, OperationCreate, in.IdempotencyKey, hash,
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			var err error
			if created, err = s.createSchedule(ctx, tx, principal, &domain, &in, zoneName, &payload, planned, now); err != nil {
				return "", nil, err
			}
			return string(created.ID), nil, nil
		})
	if err != nil {
		return model.Schedule{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if out.Replayed {
		return s.Get(ctx, principal, out.ResourceID)
	}
	return created, nil
}

// checkDomain refuses a domain that cannot send, a credential bound to
// another domain or sender, and a sender outside the domain.
func checkDomain(principal model.Principal, domain *model.Domain, from string) error {
	if principal.DomainID != "" && principal.DomainID != domain.ID {
		return model.ErrPermissionDenied
	}
	if !domain.Status.CanSend() {
		return model.Reject(reason.DomainNotVerified, "domain "+domain.Name+" is "+string(domain.Status)+"; verify it before scheduling sends from it") //nolint:wrapcheck // a rejection is returned as is
	}
	_, address, err := model.ParseMailbox(strings.TrimSpace(from))
	if err != nil {
		return model.Invalid("payload.from", "must be a mailbox such as \"Name <user@example.com>\"")
	}
	if _, host, found := strings.Cut(address, "@"); !found || !strings.EqualFold(host, domain.Name) {
		return model.Reject(reason.DomainNotAligned, "payload.from must be an address on the schedule's domain "+domain.Name) //nolint:wrapcheck // a rejection is returned as is
	}
	if principal.AllowedFrom != "" && !strings.EqualFold(principal.AllowedFrom, address) {
		return model.Reject(reason.DomainNotAligned, "this credential may send only as its allowed sender") //nolint:wrapcheck // a rejection is returned as is
	}
	return nil
}

func normalizeZone(name string) (string, *time.Location, error) {
	if name == "" {
		name = "UTC"
	}
	zone, err := cronspec.LoadZone(name)
	if err != nil {
		return "", nil, model.Invalid("timezone", "must be an IANA time zone such as Europe/Berlin")
	}
	return name, zone, nil
}

// checkPayload validates the payload as a send would be: its recipients and
// zones, the template or the content.
func (s *Service) checkPayload(ctx context.Context, orgID model.OrgID, kind model.ScheduleKind, payload *model.SchedulePayload) error {
	if err := model.CheckSchedulePayload(payload); err != nil {
		return fmt.Errorf("schedule: %w", err)
	}
	for i := range payload.Recipients {
		name := payload.Recipients[i].Timezone
		if name == "" {
			continue
		}
		if kind != model.ScheduleRecipientTZ {
			return model.Invalid("payload.recipients["+strconv.Itoa(i)+"].timezone", "only recipient_tz schedules take recipient time zones")
		}
		if _, err := cronspec.LoadZone(name); err != nil {
			return model.Invalid("payload.recipients["+strconv.Itoa(i)+"].timezone", "must be an IANA time zone such as Europe/Berlin")
		}
	}
	if payload.TemplateSlug != "" {
		if err := s.checkTemplate(ctx, orgID, payload); err != nil {
			return err
		}
	}
	request := sendRequest(payload, payload.Recipients[0].Email, "validate")
	if payload.TemplateSlug != "" {
		// Stands in for the rendered content, which the send path produces.
		request.Subject, request.Text = "template", "template"
	}
	if err := message.Validate(&request); err != nil {
		return fmt.Errorf("schedule: payload: %w", err)
	}
	return nil
}

// checkTemplate refuses a payload whose template could not be sent now. The
// content is rendered later, by the send path, from the published version of
// that moment.
func (s *Service) checkTemplate(ctx context.Context, orgID model.OrgID, payload *model.SchedulePayload) error {
	if s.d.Templates == nil {
		return model.Invalid("payload.template_slug", "templates are not available; send subject and text or html")
	}
	if err := s.d.Templates.CheckSendable(ctx, orgID, model.StreamTransactional, payload.TemplateSlug, payload.Variables); err != nil {
		return fmt.Errorf("schedule: template: %w", err)
	}
	return nil
}

// sendRequest is the message of one recipient of a run. A template payload
// carries its slug and variables; the send path renders them.
func sendRequest(payload *model.SchedulePayload, to, key string) message.SendRequest {
	return message.SendRequest{
		From: payload.From, To: []string{to}, Subject: payload.Subject, Text: payload.Text, HTML: payload.HTML,
		TemplateSlug: payload.TemplateSlug, Variables: payload.Variables, Tags: payload.Tags, IdempotencyKey: key, Stream: model.StreamTransactional, Tracking: payload.Tracking,
	}
}

// fingerprint hashes what makes two creates the same request.
func fingerprint(payload *model.SchedulePayload) string {
	sum := sha256.New()
	fields := make([]string, 0, 6+2*len(payload.Recipients))
	fields = append(fields, payload.From, payload.Subject, payload.Text, payload.HTML, payload.TemplateSlug, strings.Join(payload.Tags, ","))
	for _, recipient := range payload.Recipients {
		fields = append(fields, recipient.Email, recipient.Timezone)
	}
	for _, field := range fields {
		sum.Write([]byte(field))
		sum.Write([]byte{0})
	}
	if encoded, err := jsonOf(payload.Variables); err == nil {
		sum.Write(encoded)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func (s *Service) createSchedule(ctx context.Context, tx ports.Stores, principal model.Principal, domain *model.Domain, in *CreateInput,
	zoneName string, payload *model.SchedulePayload, planned plan, now time.Time,
) (model.Schedule, error) {
	id, err := s.d.IDs.NewUUID()
	if err != nil {
		return model.Schedule{}, fmt.Errorf("schedule: new id: %w", err)
	}
	created := model.Schedule{
		ID: model.NewScheduleID(id), OrgID: principal.OrgID, DomainID: domain.ID, Kind: in.Kind, CronExpr: in.CronExpr,
		Timezone: zoneName, NextRunAt: planned.nextRunAt, Status: model.ScheduleActive, Payload: *payload,
		CreatedAt: now, UpdatedAt: now,
	}
	if in.Kind == model.ScheduleCron {
		created.CronExpr = planned.cronExpr
	}
	if in.Kind == model.ScheduleRecipientTZ {
		created.LocalRunAt = wallOf(in.LocalRunAt)
	}
	if err := tx.Schedules.CreateSchedule(ctx, principal.OrgID, created, planned.slots); err != nil {
		return model.Schedule{}, fmt.Errorf("schedule: create: %w", err)
	}
	if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionCreate}); err != nil {
		return model.Schedule{}, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return created, nil
}

// Get returns a schedule of the caller's organization (send:read).
func (s *Service) Get(ctx context.Context, principal model.Principal, rawID string) (model.Schedule, error) {
	if err := requireScope(principal, model.ScopeSendRead); err != nil {
		return model.Schedule{}, err
	}
	id, err := model.ParseScheduleID(rawID)
	if err != nil {
		return model.Schedule{}, fmt.Errorf("schedule: %w", err)
	}
	found, err := s.d.Schedules.GetSchedule(ctx, principal.OrgID, id)
	if err != nil {
		return model.Schedule{}, fmt.Errorf("schedule: get: %w", err)
	}
	return found, nil
}

// List returns the caller's schedules, newest first (send:read).
func (s *Service) List(ctx context.Context, principal model.Principal, page model.PageRequest) (model.Page[model.Schedule], error) {
	if err := requireScope(principal, model.ScopeSendRead); err != nil {
		return model.Page[model.Schedule]{}, err
	}
	out, err := s.d.Schedules.ListSchedules(ctx, principal.OrgID, page)
	if err != nil {
		return model.Page[model.Schedule]{}, fmt.Errorf("schedule: list: %w", err)
	}
	return out, nil
}

// Slots returns the time-zone slots of a recipient_tz schedule (send:read).
func (s *Service) Slots(ctx context.Context, principal model.Principal, rawID string) ([]model.ScheduleSlot, error) {
	if err := requireScope(principal, model.ScopeSendRead); err != nil {
		return nil, err
	}
	id, err := model.ParseScheduleID(rawID)
	if err != nil {
		return nil, fmt.Errorf("schedule: %w", err)
	}
	slots, err := s.d.Schedules.ListScheduleSlots(ctx, principal.OrgID, id)
	if err != nil {
		return nil, fmt.Errorf("schedule: slots: %w", err)
	}
	return slots, nil
}
