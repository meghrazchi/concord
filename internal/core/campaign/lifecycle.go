package campaign

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/schedule"
)

// Schedule sends a draft: at sendTime, or at once when sendTime is zero. It
// stores the one-off schedule that runs the campaign and moves the campaign
// to scheduled in one transaction, so concord-scheduler claims it within its
// poll interval. It needs campaign:write and send:mkt; the domain must still
// be verified and the template still published. Scheduling a scheduled
// campaign returns it unchanged, so a retry is harmless; a campaign past
// draft is model.ErrCampaignState.
func (s *Service) Schedule(ctx context.Context, principal model.Principal, rawID string, sendTime time.Time) (model.Campaign, error) {
	if err := requireSend(principal); err != nil {
		return model.Campaign{}, err
	}
	current, err := s.load(ctx, principal.OrgID, rawID)
	if err != nil {
		return model.Campaign{}, err
	}
	if current.Status == model.CampaignScheduled {
		return current, nil
	}
	if current.Status != model.CampaignDraft {
		return model.Campaign{}, fmt.Errorf("campaign: schedule a %s campaign: %w", current.Status, model.ErrCampaignState)
	}
	domain, err := s.sendableDomain(ctx, principal, &current)
	if err != nil {
		return model.Campaign{}, err
	}
	var scheduled model.Campaign
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if scheduled, err = s.scheduleIn(ctx, tx, principal, &domain, &current, sendTime, []model.CampaignStatus{model.CampaignDraft}); err != nil {
			return err
		}
		_, err = s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionSchedule})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return model.Campaign{}, fmt.Errorf("campaign: %w", err)
	}
	return scheduled, nil
}

// sendableDomain re-checks, when the campaign is about to send, what could
// have changed since the draft: the audience still exists, the sender's
// domain is verified and the template is published.
func (s *Service) sendableDomain(ctx context.Context, principal model.Principal, current *model.Campaign) (model.Domain, error) {
	if current.AudienceID == "" {
		return model.Domain{}, model.Invalid("audience_id", "the audience of this campaign was deleted; choose another")
	}
	if _, err := s.d.Contacts.GetAudience(ctx, principal.OrgID, current.AudienceID); err != nil {
		return model.Domain{}, fmt.Errorf("campaign: audience: %w", err)
	}
	domain, err := s.d.Domains.GetDomain(ctx, principal.OrgID, current.DomainID)
	if err != nil {
		return model.Domain{}, fmt.Errorf("campaign: domain: %w", err)
	}
	if err := s.checkSendReady(ctx, principal, &domain, current); err != nil {
		return model.Domain{}, err
	}
	return domain, nil
}

func (s *Service) checkSendReady(ctx context.Context, principal model.Principal, domain *model.Domain, current *model.Campaign) error {
	if err := schedule.CheckSender(principal, domain, current.From); err != nil {
		return fmt.Errorf("campaign: sender: %w", err)
	}
	if err := s.d.Templates.CheckPublished(ctx, principal.OrgID, model.StreamMarketing, current.TemplateSlug); err != nil {
		return fmt.Errorf("campaign: template: %w", err)
	}
	return nil
}

// scheduleIn creates the campaign's schedule in tx and moves the campaign to
// scheduled from one of from.
func (s *Service) scheduleIn(ctx context.Context, tx ports.Stores, principal model.Principal, domain *model.Domain,
	current *model.Campaign, sendTime time.Time, from []model.CampaignStatus,
) (model.Campaign, error) {
	sched, err := s.d.Scheduler.ScheduleCampaign(ctx, tx, principal, domain, current.ID, current.From, sendTime)
	if err != nil {
		return model.Campaign{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	moved, err := tx.Campaigns.TransitionCampaign(ctx, principal.OrgID, current.ID, model.CampaignTransition{
		From: from, To: model.CampaignScheduled, At: s.d.Clock.Now(), ScheduleID: sched.ID, ScheduledAt: sched.NextRunAt,
	})
	if err != nil {
		return model.Campaign{}, fmt.Errorf("campaign: schedule: %w", err)
	}
	return moved, nil
}

// running are the statuses of a campaign that has a send to hold back.
var running = []model.CampaignStatus{model.CampaignScheduled, model.CampaignFanningOut}

// Pause holds a scheduled or sending campaign back: its schedule is paused,
// which fences out a run in flight, and the fan-out keeps its place. Pausing
// a paused campaign returns it unchanged. Needs campaign:write and send:mkt.
func (s *Service) Pause(ctx context.Context, principal model.Principal, rawID string) (model.Campaign, error) {
	if err := requireSend(principal); err != nil {
		return model.Campaign{}, err
	}
	current, err := s.load(ctx, principal.OrgID, rawID)
	if err != nil {
		return model.Campaign{}, err
	}
	if current.Status == model.CampaignPaused {
		return current, nil
	}
	if !slices.Contains(running, current.Status) {
		return model.Campaign{}, fmt.Errorf("campaign: pause a %s campaign: %w", current.Status, model.ErrCampaignState)
	}
	if err := s.changeSchedule(ctx, &current, func(id string) error {
		_, err := s.d.Scheduler.PauseCampaignRun(ctx, principal, id)
		return err //nolint:wrapcheck // wrapped by changeSchedule
	}); err != nil {
		return model.Campaign{}, err
	}
	return s.moveWithAudit(ctx, principal, &current, model.CampaignTransition{From: append(slices.Clone(running), model.CampaignPaused), To: model.CampaignPaused}, ActionPause)
}

// Cancel ends a campaign for good: its schedule is canceled, which fences
// out a run in flight. Messages already accepted are not recalled. Canceling
// a canceled campaign returns it unchanged; a finished one is
// model.ErrCampaignState. Needs campaign:write and send:mkt.
func (s *Service) Cancel(ctx context.Context, principal model.Principal, rawID string) (model.Campaign, error) {
	if err := requireSend(principal); err != nil {
		return model.Campaign{}, err
	}
	current, err := s.load(ctx, principal.OrgID, rawID)
	if err != nil {
		return model.Campaign{}, err
	}
	switch {
	case current.Status == model.CampaignCanceled:
		return current, nil
	case current.Status.Finished():
		return model.Campaign{}, fmt.Errorf("campaign: cancel a %s campaign: %w", current.Status, model.ErrCampaignState)
	}
	if err := s.changeSchedule(ctx, &current, func(id string) error {
		_, err := s.d.Scheduler.CancelCampaignRun(ctx, principal, id)
		return err //nolint:wrapcheck // wrapped by changeSchedule
	}); err != nil {
		return model.Campaign{}, err
	}
	from := append(slices.Clone(running), model.CampaignDraft, model.CampaignPaused, model.CampaignCanceled)
	return s.moveWithAudit(ctx, principal, &current, model.CampaignTransition{From: from, To: model.CampaignCanceled}, ActionCancel)
}

// changeSchedule applies change to the campaign's schedule, if it has one. A
// schedule that already finished means the campaign finished meanwhile: that
// is the campaign's state conflict, not the schedule's.
func (s *Service) changeSchedule(_ context.Context, current *model.Campaign, change func(scheduleID string) error) error {
	if current.ScheduleID == "" {
		return nil
	}
	if err := change(string(current.ScheduleID)); err != nil {
		if errors.Is(err, model.ErrScheduleState) {
			return fmt.Errorf("campaign: its schedule already finished: %w", model.ErrCampaignState)
		}
		return fmt.Errorf("campaign: schedule: %w", err)
	}
	return nil
}

// Resume continues a paused campaign where its cursor stopped: now, whatever
// the time that has passed. The paused schedule resumes; when the schedule
// already ended (a fan-out that paused itself for QUOTA_EXCEEDED completes
// its run) a new one is created. Resuming a scheduled or sending campaign
// returns it unchanged. Needs campaign:write and send:mkt.
func (s *Service) Resume(ctx context.Context, principal model.Principal, rawID string) (model.Campaign, error) {
	if err := requireSend(principal); err != nil {
		return model.Campaign{}, err
	}
	current, err := s.load(ctx, principal.OrgID, rawID)
	if err != nil {
		return model.Campaign{}, err
	}
	if slices.Contains(running, current.Status) {
		return current, nil
	}
	if current.Status != model.CampaignPaused {
		return model.Campaign{}, fmt.Errorf("campaign: resume a %s campaign: %w", current.Status, model.ErrCampaignState)
	}
	domain, err := s.sendableDomain(ctx, principal, &current)
	if err != nil {
		return model.Campaign{}, err
	}
	sched, err := s.d.Schedules.GetSchedule(ctx, principal.OrgID, current.ScheduleID)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return model.Campaign{}, fmt.Errorf("campaign: schedule: %w", err)
	}
	if err == nil && sched.Status == model.SchedulePaused {
		if _, err := s.d.Scheduler.ResumeCampaignRun(ctx, principal, string(sched.ID)); err != nil {
			return model.Campaign{}, fmt.Errorf("campaign: schedule: %w", err)
		}
		return s.moveWithAudit(ctx, principal, &current, model.CampaignTransition{From: []model.CampaignStatus{model.CampaignPaused}, To: model.CampaignScheduled}, ActionResume)
	}
	if err == nil && !sched.Status.Finished() {
		return s.moveWithAudit(ctx, principal, &current, model.CampaignTransition{From: []model.CampaignStatus{model.CampaignPaused}, To: model.CampaignScheduled}, ActionResume)
	}
	var resumed model.Campaign
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if resumed, err = s.scheduleIn(ctx, tx, principal, &domain, &current, time.Time{}, []model.CampaignStatus{model.CampaignPaused}); err != nil {
			return err
		}
		_, err = s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionResume})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return model.Campaign{}, fmt.Errorf("campaign: %w", err)
	}
	return resumed, nil
}

// moveWithAudit applies a status change with its audit event.
func (s *Service) moveWithAudit(ctx context.Context, principal model.Principal, current *model.Campaign, change model.CampaignTransition, action string) (model.Campaign, error) {
	change.At = s.d.Clock.Now()
	if change.To == model.CampaignCanceled {
		change.CompletedAt = change.At
	}
	var moved model.Campaign
	err := s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if moved, err = tx.Campaigns.TransitionCampaign(ctx, principal.OrgID, current.ID, change); err != nil {
			return fmt.Errorf("campaign: %s: %w", action, err)
		}
		_, err = s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: action})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return model.Campaign{}, fmt.Errorf("campaign: %w", err)
	}
	return moved, nil
}
