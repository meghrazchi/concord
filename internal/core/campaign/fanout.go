package campaign

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/schedule"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Reason tokens of contacts a campaign does not send to. They are fixed
// words, never data of the contact.
const (
	reasonPendingConfirmation = "PENDING_CONFIRMATION"
	reasonNoConsent           = "NO_CONSENT"
	reasonUnsubscribed        = "UNSUBSCRIBED"
	reasonBounced             = "BOUNCED"
	reasonComplained          = "COMPLAINED"
)

const (
	// listingDone is the cursor of a campaign whose audience was walked to
	// the end, so a restart does not walk it again.
	listingDone = "end"
	// failStreak is how many contacts in a row a campaign-wide refusal may
	// hit, with no message accepted in between, before the campaign fails.
	failStreak = 5
	// tagCampaign marks every message of a campaign.
	tagCampaign = "campaign"
)

// pausingReasons are the answers of the send path that say "not now" for
// every contact: the campaign pauses and keeps its place.
var pausingReasons = []reason.Reason{reason.QuotaExceeded, reason.RateLimited, reason.SendingPaused}

// campaignWideReasons are the refusals that condemn the whole campaign (its
// template, its domain or its content), not one contact.
var campaignWideReasons = []reason.Reason{
	reason.TemplateNotFound, reason.TemplateInvalid, reason.DomainNotVerified, reason.DomainNotAligned,
	reason.ContentRejected, reason.ComplianceMissing, reason.SpamScoreTooHigh, reason.MalwareDetected,
}

// stop says why a batch ended before its last contact.
type stop struct {
	// pause: the campaign waits (QUOTA_EXCEEDED and the like); otherwise it
	// failed.
	pause bool
	// reasonCode is the reason that stopped it.
	reasonCode string
}

// fanOutRun is one FanOut call in progress.
type fanOutRun struct {
	campaign   model.Campaign
	audience   model.ContactFilter
	principal  model.Principal
	checkpoint func(context.Context) error
	progress   schedule.CampaignProgress
	streak     int
}

// FanOut sends the campaign's audience in batches and completes the
// campaign, continuing at the recorded cursor when an earlier run stopped.
// It is the run of the campaign's schedule (schedule.CampaignRunner):
// checkpoint renews the schedule's lease between batches, and its
// model.ErrLeaseStale ends the run without another word. A campaign that is
// not waiting to be sent (paused or canceled meanwhile) is left alone.
func (s *Service) FanOut(ctx context.Context, orgID model.OrgID, id model.CampaignID, checkpoint func(context.Context) error) (schedule.CampaignProgress, error) {
	campaign, err := s.d.Campaigns.GetCampaign(ctx, orgID, id)
	if err != nil {
		return schedule.CampaignProgress{}, fmt.Errorf("campaign: fan-out: %w", err)
	}
	now := s.d.Clock.Now()
	first := campaign.StartedAt.IsZero()
	campaign, err = s.d.Campaigns.TransitionCampaign(ctx, orgID, id, model.CampaignTransition{
		From: running, To: model.CampaignFanningOut, At: now, StartedAt: now,
	})
	if errors.Is(err, model.ErrCampaignState) {
		s.metrics.ended(ctx, "stopped")
		return schedule.CampaignProgress{}, nil
	}
	if err != nil {
		return schedule.CampaignProgress{}, fmt.Errorf("campaign: fan-out: %w", err)
	}
	if first && !campaign.ScheduledAt.IsZero() {
		s.metrics.started(ctx, now.Sub(campaign.ScheduledAt))
	}
	run := &fanOutRun{
		campaign: campaign, checkpoint: checkpoint,
		principal: model.Principal{OrgID: orgID, Kind: model.CredentialScheduler, Scopes: []model.Scope{model.ScopeSendMkt}, DomainID: campaign.DomainID},
	}
	return s.walk(ctx, run)
}

// step says what a batch leaves to do.
type step int

const (
	// stepMore: another batch follows.
	stepMore step = iota
	// stepDone: the audience was walked to its end.
	stepDone
	// stepEnded: the run ends here (the campaign paused, failed or was
	// stopped); its state is already written.
	stepEnded
)

// walk runs batches until the audience is done or the run ends.
func (s *Service) walk(ctx context.Context, run *fanOutRun) (schedule.CampaignProgress, error) {
	if run.campaign.Cursor != listingDone {
		filter, ok, err := s.audienceFilter(ctx, run.campaign)
		if err != nil {
			return run.progress, err
		}
		if !ok {
			return run.progress, s.fail(ctx, run, string(reason.NotFound))
		}
		run.audience = filter
	}
	for run.campaign.Cursor != listingDone {
		next, err := s.batch(ctx, run)
		if err != nil {
			return run.progress, err
		}
		if next == stepEnded {
			return run.progress, nil
		}
		if next == stepMore {
			if err := run.checkpoint(ctx); err != nil {
				return run.progress, err
			}
		}
	}
	return run.progress, s.complete(ctx, run)
}

// audienceFilter is the contact filter that selects the campaign's
// audience; false when the audience no longer exists.
func (s *Service) audienceFilter(ctx context.Context, campaign model.Campaign) (model.ContactFilter, bool, error) {
	if campaign.AudienceID == "" {
		return model.ContactFilter{}, false, nil
	}
	audience, err := s.d.Contacts.GetAudience(ctx, campaign.OrgID, campaign.AudienceID)
	if errors.Is(err, model.ErrNotFound) {
		return model.ContactFilter{}, false, nil
	}
	if err != nil {
		return model.ContactFilter{}, false, fmt.Errorf("campaign: audience: %w", err)
	}
	if audience.Kind == model.AudienceSegment {
		return model.ContactFilter{Segment: audience.Filter}, true, nil
	}
	return model.ContactFilter{AudienceID: audience.ID}, true, nil
}

// batch handles one page of contacts: it decides and sends each contact that
// has no outcome yet, then records the outcomes, the cursor and the counters
// in one transaction. A batch that is interrupted (a pause, a failure, an
// unavailable send path) records what it did and keeps the cursor where the
// batch began, so the next run reads the page again and skips the contacts
// that have an outcome.
func (s *Service) batch(ctx context.Context, run *fanOutRun) (step, error) {
	began := s.d.Clock.Now()
	campaign := &run.campaign
	page, err := s.d.Contacts.ListContacts(ctx, campaign.OrgID, run.audience, model.PageRequest{Size: model.CampaignBatchSize, Cursor: cursorOf(campaign.Cursor)})
	if err != nil {
		return stepEnded, fmt.Errorf("campaign: list contacts: %w", err)
	}
	known, err := s.d.Campaigns.CampaignRecipientOutcomes(ctx, campaign.OrgID, campaign.ID, contactIDs(page.Items))
	if err != nil {
		return stepEnded, fmt.Errorf("campaign: outcomes: %w", err)
	}
	recipients, halt, sendErr := s.sendPage(ctx, run, page.Items, known)
	next := nextCursor(&page)
	if halt != nil || sendErr != nil {
		next = campaign.Cursor
	}
	moved, err := s.d.Campaigns.RecordCampaignBatch(ctx, campaign.OrgID, campaign.ID, model.CampaignBatch{Cursor: next, Recipients: recipients, At: s.d.Clock.Now()})
	if errors.Is(err, model.ErrCampaignState) {
		s.metrics.ended(ctx, "stopped")
		return stepEnded, nil
	}
	if err != nil {
		return stepEnded, fmt.Errorf("campaign: record batch: %w", err)
	}
	s.account(ctx, run, &moved)
	s.metrics.batch(ctx, s.d.Clock.Now().Sub(began))
	switch {
	case sendErr != nil:
		return stepEnded, sendErr
	case halt != nil && halt.pause:
		return stepEnded, s.holdAtCursor(ctx, run, halt.reasonCode)
	case halt != nil:
		return stepEnded, s.fail(ctx, run, halt.reasonCode)
	case next == listingDone:
		return stepDone, nil
	default:
		return stepMore, nil
	}
}

// cursorOf is the page cursor of a stored cursor: the empty one starts the
// audience.
func cursorOf(stored string) string {
	if stored == listingDone {
		return ""
	}
	return stored
}

// nextCursor is where the batch after this page starts.
func nextCursor(page *model.Page[model.Contact]) string {
	if page.NextCursor == "" {
		return listingDone
	}
	return page.NextCursor
}

func contactIDs(contacts []model.Contact) []model.ContactID {
	ids := make([]model.ContactID, len(contacts))
	for i := range contacts {
		ids[i] = contacts[i].ID
	}
	return ids
}

// account moves the stored counts into the run's progress and the metrics.
func (s *Service) account(ctx context.Context, run *fanOutRun, moved *model.Campaign) {
	added := model.CampaignCounts{
		Total: moved.Counts.Total - run.campaign.Counts.Total, Sent: moved.Counts.Sent - run.campaign.Counts.Sent,
		Suppressed: moved.Counts.Suppressed - run.campaign.Counts.Suppressed, Skipped: moved.Counts.Skipped - run.campaign.Counts.Skipped,
	}
	run.campaign = *moved
	run.progress.Sent += int(added.Sent)
	run.progress.Refused += int(added.Skipped)
	s.metrics.counted(ctx, added)
}

// sendPage decides every contact of a page that has no outcome yet. It
// returns the outcomes so far even when it stops early, with why: a halt (the
// whole campaign waits or fails) or an error (retry the run).
func (s *Service) sendPage(ctx context.Context, run *fanOutRun, contacts []model.Contact, known map[model.ContactID]model.CampaignRecipient) ([]model.CampaignRecipient, *stop, error) {
	recipients := make([]model.CampaignRecipient, 0, len(contacts))
	for i := range contacts {
		if _, done := known[contacts[i].ID]; done {
			continue
		}
		recipient, halt, err := s.decide(ctx, run, &contacts[i])
		if err != nil || halt != nil {
			return recipients, halt, err
		}
		recipients = append(recipients, recipient)
	}
	return recipients, nil, nil
}

// decide gives one contact its outcome, sending the message of a subscribed
// one through the normal send path of the marketing stream.
func (s *Service) decide(ctx context.Context, run *fanOutRun, contact *model.Contact) (model.CampaignRecipient, *stop, error) {
	recipient := model.CampaignRecipient{ContactID: contact.ID}
	if outcome, why := classify(contact); outcome != "" {
		recipient.Outcome, recipient.Reason = outcome, why
		return recipient, nil, nil
	}
	request := s.requestFor(&run.campaign, contact)
	result, err := s.d.Sender.SendScheduled(ctx, run.principal, &request)
	if err != nil {
		return s.refused(run, recipient, err)
	}
	if len(result.Recipients) != 1 {
		return recipient, nil, fmt.Errorf("campaign: send: %w", model.ErrUnavailable)
	}
	switch accepted := result.Recipients[0]; accepted.Status {
	case model.RecipientQueued:
		run.streak = 0
		recipient.Outcome, recipient.MessageID = model.OutcomeSent, result.MessageID
	case model.RecipientSuppressed:
		recipient.Outcome, recipient.Reason = model.OutcomeSuppressed, orDefault(string(accepted.Reason), string(reason.Suppressed))
	default:
		return s.judge(run, recipient, accepted.Reason)
	}
	return recipient, nil, nil
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// classify says why a contact is not sent to: "" for a contact that is.
// Only a subscribed contact with a recorded consent is mailed; suppression
// of the address is checked again by the send path.
func classify(contact *model.Contact) (model.CampaignOutcome, string) {
	switch contact.Status {
	case model.ContactSubscribed:
		if contact.Consent.Source == "" {
			return model.OutcomeSkipped, reasonNoConsent
		}
		return "", ""
	case model.ContactPending:
		return model.OutcomeSkipped, reasonPendingConfirmation
	case model.ContactUnsubscribed:
		return model.OutcomeSuppressed, reasonUnsubscribed
	case model.ContactBounced:
		return model.OutcomeSuppressed, reasonBounced
	case model.ContactComplained:
		return model.OutcomeSuppressed, reasonComplained
	default:
		return model.OutcomeSkipped, reasonNoConsent
	}
}

// requestFor is the marketing message of one contact. The contact's
// attributes are the template variables, over those of the campaign. The
// idempotency key is the campaign and the contact: the same pair is accepted
// once, however often a run repeats it.
func (s *Service) requestFor(campaign *model.Campaign, contact *model.Contact) message.SendRequest {
	variables := make(map[string]any, len(campaign.Variables)+len(contact.Attributes)+1)
	variables["email"] = contact.Email
	maps.Copy(variables, campaign.Variables)
	maps.Copy(variables, contact.Attributes)
	return message.SendRequest{
		From: campaign.From, To: []string{contact.Email}, TemplateSlug: campaign.TemplateSlug, Variables: variables,
		Tags:           []string{tagCampaign, tagCampaign + "-" + string(campaign.ID)},
		IdempotencyKey: "cmp-" + string(campaign.ID) + "-" + string(contact.ID), Stream: model.StreamMarketing,
	}
}

// refused turns an error of the send path into an outcome: a refusal of a
// gate is the contact's (or the campaign's) outcome; anything else is an
// error that retries the run.
func (s *Service) refused(run *fanOutRun, recipient model.CampaignRecipient, err error) (model.CampaignRecipient, *stop, error) {
	var rejection *model.RejectionError
	var invalid *model.ValidationError
	switch {
	case errors.As(err, &rejection):
		return s.judge(run, recipient, rejection.Reason)
	case errors.As(err, &invalid):
		return s.judge(run, recipient, reason.InvalidArgument)
	default:
		return recipient, nil, fmt.Errorf("campaign: send: %w", err)
	}
}

// judge records a refusal as a skipped contact, and stops the campaign when
// the refusal is about the campaign: waiting for the same reasons that
// pause the send path, failing when a refusal that condemns the campaign
// repeats.
func (s *Service) judge(run *fanOutRun, recipient model.CampaignRecipient, why reason.Reason) (model.CampaignRecipient, *stop, error) {
	switch {
	case slices.Contains(pausingReasons, why):
		return recipient, &stop{pause: true, reasonCode: string(why)}, nil
	case slices.Contains(campaignWideReasons, why):
		run.streak++
		if run.streak >= failStreak {
			return recipient, &stop{reasonCode: string(why)}, nil
		}
	default:
		run.streak = 0
	}
	recipient.Outcome, recipient.Reason = model.OutcomeSkipped, string(why)
	if run.progress.Reason == "" {
		run.progress.Reason = string(why)
	}
	return recipient, nil, nil
}

// holdAtCursor holds the campaign back at its cursor, with the reason that made it
// wait; the run completes and Resume continues the fan-out.
func (s *Service) holdAtCursor(ctx context.Context, run *fanOutRun, code string) error {
	_, err := s.d.Campaigns.TransitionCampaign(ctx, run.campaign.OrgID, run.campaign.ID, model.CampaignTransition{
		From: []model.CampaignStatus{model.CampaignFanningOut}, To: model.CampaignPaused, At: s.d.Clock.Now(), FailureReason: code,
	})
	if err != nil && !errors.Is(err, model.ErrCampaignState) {
		return fmt.Errorf("campaign: pause: %w", err)
	}
	run.progress.Reason = code
	s.metrics.ended(ctx, "paused")
	s.d.Logger.WarnContext(ctx, "campaign paused by the send path", "campaign_id", string(run.campaign.ID), "reason", code)
	return nil
}

// fail ends the campaign for a reason that will not go away by itself.
func (s *Service) fail(ctx context.Context, run *fanOutRun, code string) error {
	now := s.d.Clock.Now()
	_, err := s.d.Campaigns.TransitionCampaign(ctx, run.campaign.OrgID, run.campaign.ID, model.CampaignTransition{
		From: []model.CampaignStatus{model.CampaignFanningOut}, To: model.CampaignFailed, At: now, CompletedAt: now, FailureReason: code,
	})
	if err != nil && !errors.Is(err, model.ErrCampaignState) {
		return fmt.Errorf("campaign: fail: %w", err)
	}
	run.progress.Reason = code
	s.metrics.ended(ctx, "failed")
	s.d.Logger.WarnContext(ctx, "campaign failed", "campaign_id", string(run.campaign.ID), "reason", code)
	return nil
}

// complete ends a campaign whose audience was walked to the end.
func (s *Service) complete(ctx context.Context, run *fanOutRun) error {
	now := s.d.Clock.Now()
	err := s.d.Tx.InTenantTx(ctx, run.campaign.OrgID, func(ctx context.Context, tx ports.Stores) error {
		_, err := tx.Campaigns.TransitionCampaign(ctx, run.campaign.OrgID, run.campaign.ID, model.CampaignTransition{
			From: []model.CampaignStatus{model.CampaignFanningOut}, To: model.CampaignCompleted, At: now, CompletedAt: now,
		})
		if err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		_, err = s.d.Audit.RecordService(ctx, tx.Audit, run.campaign.OrgID, serviceName, audit.Entry{Action: ActionComplete})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if errors.Is(err, model.ErrCampaignState) {
		s.metrics.ended(ctx, "stopped")
		return nil
	}
	if err != nil {
		return fmt.Errorf("campaign: complete: %w", err)
	}
	s.metrics.ended(ctx, "completed")
	return nil
}

// Abandon fails a campaign whose run was given up after
// model.MaxScheduleRunAttempts claims (schedule.CampaignRunner).
func (s *Service) Abandon(ctx context.Context, orgID model.OrgID, id model.CampaignID, reasonCode string) error {
	now := s.d.Clock.Now()
	_, err := s.d.Campaigns.TransitionCampaign(ctx, orgID, id, model.CampaignTransition{
		From: running, To: model.CampaignFailed, At: now, CompletedAt: now, FailureReason: orDefault(strings.TrimSpace(reasonCode), string(reason.Unavailable)),
	})
	if err != nil && !errors.Is(err, model.ErrCampaignState) {
		return fmt.Errorf("campaign: abandon: %w", err)
	}
	s.metrics.ended(ctx, "failed")
	return nil
}
