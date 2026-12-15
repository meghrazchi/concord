package schedule

import (
	"context"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// A campaign has no timing or fencing of its own: its send time is a
// one-off schedule whose payload names the campaign. concord-scheduler claims
// it like any other schedule, under a lease epoch, and Execute hands the run
// to the CampaignRunner instead of sending a payload to listed recipients.
// Everything that fences a run (the claim, the renewals, pause and cancel
// raising the epoch, the idempotent completion) is the schedule's.

// CampaignRunner fans a campaign out during a claimed run (campaign.Service).
type CampaignRunner interface {
	// FanOut sends the campaign's audience in batches, from where the
	// campaign left off, calling checkpoint between batches: it renews the
	// run's lease and fails with model.ErrLeaseStale once another claim
	// replaced this one, which stops the fan-out. A campaign that is not
	// waiting to be sent (paused or canceled meanwhile) is left as it is.
	FanOut(ctx context.Context, orgID model.OrgID, id model.CampaignID, checkpoint func(context.Context) error) (CampaignProgress, error)
	// Abandon fails a campaign whose run was given up after
	// model.MaxScheduleRunAttempts claims.
	Abandon(ctx context.Context, orgID model.OrgID, id model.CampaignID, reasonCode string) error
}

// CampaignProgress is what one run of a campaign did.
type CampaignProgress struct {
	// Sent counts messages accepted for delivery in this run, Refused the
	// contacts a gate refused.
	Sent, Refused int
	// Reason is the reason code of the first refusal, if any.
	Reason string
}

// SetCampaignRunner wires the campaign use case. It is called once at start
// up, before the first run; the two services depend on each other, so it is
// not a constructor argument.
func (s *Service) SetCampaignRunner(runner CampaignRunner) { s.campaigns = runner }

// CheckSender refuses a domain that cannot send, a credential bound to
// another domain or sender, and a sender outside the domain.
func CheckSender(principal model.Principal, domain *model.Domain, from string) error {
	return checkDomain(principal, domain, from)
}

// ScheduleCampaign stores, in tx, the one-off schedule that runs a campaign
// at runAt (the zero time: now) as the principal's organization. The caller
// holds the transaction so the schedule and the campaign's move to
// "scheduled" commit together. It needs send:mkt, the scope that sends
// marketing mail.
func (s *Service) ScheduleCampaign(ctx context.Context, tx ports.Stores, principal model.Principal, domain *model.Domain,
	campaignID model.CampaignID, from string, runAt time.Time,
) (model.Schedule, error) {
	if err := requireScope(principal, model.ScopeSendMkt); err != nil {
		return model.Schedule{}, err
	}
	if err := checkDomain(principal, domain, from); err != nil {
		return model.Schedule{}, err
	}
	now := s.d.Clock.Now()
	if runAt.IsZero() {
		runAt = now
	}
	if problem := windowProblem(runAt, now); problem != "" {
		return model.Schedule{}, model.Invalid("send_time", problem)
	}
	if runAt.Before(now) {
		runAt = now // within the grace for clock skew: send now
	}
	id, err := s.d.IDs.NewUUID()
	if err != nil {
		return model.Schedule{}, fmt.Errorf("schedule: new id: %w", err)
	}
	created := model.Schedule{
		ID: model.NewScheduleID(id), OrgID: principal.OrgID, DomainID: domain.ID, Kind: model.ScheduleOneOff, Timezone: "UTC",
		NextRunAt: storedInstant(runAt), Status: model.ScheduleActive, CreatedAt: now, UpdatedAt: now,
		Payload: model.SchedulePayload{From: from, CampaignID: campaignID},
	}
	if err := tx.Schedules.CreateSchedule(ctx, principal.OrgID, created, nil); err != nil {
		return model.Schedule{}, fmt.Errorf("schedule: create: %w", err)
	}
	if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionCreate}); err != nil {
		return model.Schedule{}, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return created, nil
}

// PauseCampaignRun pauses the schedule of a campaign, fencing out a run in
// flight (send:mkt).
func (s *Service) PauseCampaignRun(ctx context.Context, principal model.Principal, rawID string) (model.Schedule, error) {
	return s.change(ctx, principal, model.ScopeSendMkt, rawID, ActionPause, model.SchedulePaused,
		func(ctx context.Context, tx ports.Stores, id model.ScheduleID, now time.Time) (model.Schedule, error) {
			return tx.Schedules.PauseSchedule(ctx, principal.OrgID, id, now)
		})
}

// ResumeCampaignRun makes the paused schedule of a campaign due now. Unlike
// Resume, it has no grace period: a campaign paused for a day continues
// where its cursor stopped (send:mkt).
func (s *Service) ResumeCampaignRun(ctx context.Context, principal model.Principal, rawID string) (model.Schedule, error) {
	return s.change(ctx, principal, model.ScopeSendMkt, rawID, ActionResume, model.ScheduleActive,
		func(ctx context.Context, tx ports.Stores, id model.ScheduleID, now time.Time) (model.Schedule, error) {
			return tx.Schedules.ResumeSchedule(ctx, principal.OrgID, id, now, now)
		})
}

// CancelCampaignRun ends the schedule of a campaign for good, fencing out a
// run in flight (send:mkt).
func (s *Service) CancelCampaignRun(ctx context.Context, principal model.Principal, rawID string) (model.Schedule, error) {
	return s.change(ctx, principal, model.ScopeSendMkt, rawID, ActionCancel, model.ScheduleCanceled,
		func(ctx context.Context, tx ports.Stores, id model.ScheduleID, now time.Time) (model.Schedule, error) {
			return tx.Schedules.CancelSchedule(ctx, principal.OrgID, id, now)
		})
}

// runCampaign is the run of a campaign schedule: it fans the campaign out,
// renewing the lease between batches.
func (s *Service) runCampaign(ctx context.Context, run *runState) error {
	if s.campaigns == nil {
		return fmt.Errorf("schedule: campaign run: %w", model.ErrUnavailable)
	}
	progress, err := s.campaigns.FanOut(ctx, run.sched.OrgID, run.sched.Payload.CampaignID, func(ctx context.Context) error {
		return s.renewNow(ctx, run)
	})
	if err != nil {
		return fmt.Errorf("schedule: campaign run: %w", err)
	}
	run.result.Sent, run.result.Refused, run.result.Reason = progress.Sent, progress.Refused, progress.Reason
	run.result.Outcome = outcomeOf(progress.Sent, progress.Refused)
	return nil
}

// abandonCampaign fails the campaign of an abandoned run.
func (s *Service) abandonCampaign(ctx context.Context, run *runState) error {
	if s.campaigns == nil {
		return nil
	}
	if err := s.campaigns.Abandon(ctx, run.sched.OrgID, run.sched.Payload.CampaignID, run.result.Reason); err != nil {
		return fmt.Errorf("schedule: abandon campaign: %w", err)
	}
	return nil
}

// renewNow extends the lease of the run's claim; model.ErrLeaseStale when
// another claim replaced it.
func (s *Service) renewNow(ctx context.Context, run *runState) error {
	until, err := s.d.Schedules.RenewScheduleLease(ctx, run.sched.OrgID, run.sched.ID, run.epoch, s.d.Clock.Now(), s.d.Lease)
	if err != nil {
		return s.staleOr(ctx, "renew", err)
	}
	run.leaseUntil, run.sinceRenew = until, 1
	return nil
}
