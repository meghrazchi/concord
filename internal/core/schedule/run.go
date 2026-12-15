package schedule

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// renewEvery bounds how many sends happen between two lease renewals.
const renewEvery = 20

// ClaimDue leases up to limit due schedules to the calling scheduler and
// returns them with their fencing epochs. Only concord-scheduler calls it.
func (s *Service) ClaimDue(ctx context.Context, limit int) ([]model.ScheduleClaim, error) {
	claims, err := s.d.Schedules.ClaimDueSchedules(ctx, s.d.Clock.Now(), s.d.Lease, limit)
	if err != nil {
		return nil, fmt.Errorf("schedule: claim: %w", err)
	}
	s.metrics.claimed(ctx, len(claims))
	return claims, nil
}

// Renew extends the lease of a claim; model.ErrLeaseStale when the epoch is
// no longer the schedule's.
func (s *Service) Renew(ctx context.Context, orgID model.OrgID, rawID string, epoch int64) (time.Time, error) {
	id, err := model.ParseScheduleID(rawID)
	if err != nil {
		return time.Time{}, fmt.Errorf("schedule: %w", err)
	}
	until, err := s.d.Schedules.RenewScheduleLease(ctx, orgID, id, epoch, s.d.Clock.Now(), s.d.Lease)
	if err != nil {
		return time.Time{}, s.staleOr(ctx, "renew", err)
	}
	return until, nil
}

// staleOr counts a stale lease and wraps err.
func (s *Service) staleOr(ctx context.Context, operation string, err error) error {
	if errors.Is(err, model.ErrLeaseStale) {
		s.metrics.rejectedStale(ctx, operation)
	}
	return fmt.Errorf("schedule: %s: %w", operation, err)
}

// RunResult is what a run did.
type RunResult struct {
	// Outcome summarizes the run.
	Outcome model.ScheduleRunOutcome
	// Reason is the reason code of the first refusal, if any.
	Reason string
	// Sent counts messages accepted for delivery, Refused those that a gate
	// refused (policy, suppression, validation).
	Sent, Refused int
	// Status and NextRunAt are the schedule's state after the run.
	Status    model.ScheduleStatus
	NextRunAt time.Time
}

// runState is one run in progress.
type runState struct {
	sched      model.Schedule
	epoch      int64
	dueAt      time.Time
	leaseUntil time.Time
	sinceRenew int
	result     RunResult
}

// Execute performs the run a claim leased: it sends the payload through the
// normal send path and completes the run. epoch is the fencing token of the
// claim; a stale one changes and sends nothing (model.ErrLeaseStale).
//
// Executing a run that already completed under the same epoch returns its
// result without sending again. A run that fails midway (the send path is
// unavailable) returns the error; the lease later expires, the schedule is
// claimed again and the run repeats, and the deterministic idempotency keys
// of its messages make the repeat replay what was already accepted. After
// model.MaxScheduleRunAttempts attempts the run is abandoned.
func (s *Service) Execute(ctx context.Context, orgID model.OrgID, rawID string, epoch int64) (RunResult, error) {
	id, err := model.ParseScheduleID(rawID)
	if err != nil {
		return RunResult{}, fmt.Errorf("schedule: %w", err)
	}
	sched, err := s.d.Schedules.GetSchedule(ctx, orgID, id)
	if err != nil {
		return RunResult{}, fmt.Errorf("schedule: execute: %w", err)
	}
	if sched.CompletedEpoch == epoch && epoch > 0 {
		return RunResult{Outcome: sched.LastRunOutcome, Reason: sched.LastRunReason, Status: sched.Status, NextRunAt: sched.NextRunAt}, nil
	}
	if sched.LeaseEpoch != epoch || sched.Status != model.ScheduleRunning {
		return RunResult{}, s.staleOr(ctx, "execute", model.ErrLeaseStale)
	}
	owner := strconv.FormatInt(epoch, 10)
	release, err := s.lock(ctx, string(id), owner)
	if err != nil {
		return RunResult{}, err
	}
	defer release()

	run := &runState{sched: sched, epoch: epoch, dueAt: sched.NextRunAt, leaseUntil: sched.LeaseUntil}
	s.metrics.started(ctx, s.d.Clock.Now().Sub(run.dueAt))
	if sched.RunAttempts > model.MaxScheduleRunAttempts {
		run.result = RunResult{Outcome: model.RunAbandoned, Reason: string(reason.Unavailable)}
		if err := s.closeDueSlots(ctx, run); err != nil {
			return RunResult{}, err
		}
	} else if err := s.send(ctx, run); err != nil {
		return RunResult{}, err
	}
	return s.finish(ctx, run)
}

// lock takes the Valkey lock of the schedule. A lock held by another owner
// means another scheduler is running it: stale. A locker that is down only
// logs, since the lease epoch is the authority.
func (s *Service) lock(ctx context.Context, id, owner string) (func(), error) {
	if s.d.Locker == nil {
		return func() {}, nil
	}
	key := id
	held, err := s.d.Locker.Acquire(ctx, key, owner, s.d.LockTTL)
	switch {
	case err != nil:
		s.d.Logger.WarnContext(ctx, "schedule lock unavailable; the lease epoch decides", "schedule_id", id)
		return func() {}, nil //nolint:nilerr // the lock is a first line of defense; the lease epoch decides
	case !held:
		return nil, s.staleOr(ctx, "lock", model.ErrLeaseStale)
	}
	return func() {
		// The caller's context may be canceled by now; the release must still go out.
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.d.Locker.Release(releaseCtx, key, owner); err != nil {
			s.d.Logger.WarnContext(ctx, "schedule lock release failed; it expires on its own", "schedule_id", id)
		}
	}, nil
}

// send sends the messages of every due recipient and completes their slots.
func (s *Service) send(ctx context.Context, run *runState) error {
	slots, err := s.d.Schedules.ListScheduleSlots(ctx, run.sched.OrgID, run.sched.ID)
	if err != nil {
		return fmt.Errorf("schedule: slots: %w", err)
	}
	content, err := s.content(ctx, run.sched.OrgID, &run.sched.Payload)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) || errors.Is(err, model.ErrInvalid) {
			run.result = RunResult{Outcome: model.RunFailed, Reason: string(reason.InvalidArgument)}
			return s.closeDueSlots(ctx, run)
		}
		return err
	}
	principal := model.Principal{
		OrgID: run.sched.OrgID, Kind: model.CredentialScheduler, Scopes: []model.Scope{model.ScopeSendTx}, DomainID: run.sched.DomainID,
	}
	now := s.d.Clock.Now()
	for _, group := range dueGroups(&run.sched, slots, now) {
		for _, recipient := range group.recipients {
			if err := s.renewIfNeeded(ctx, run); err != nil {
				return err
			}
			req := sendRequest(&run.sched.Payload, content, recipient.Email, runKey(run.sched.ID, run.dueAt, group.zone, recipient.Email))
			if err := s.sendOne(ctx, run, principal, &req); err != nil {
				return err
			}
		}
		if run.sched.Kind == model.ScheduleRecipientTZ {
			err := s.d.Schedules.CompleteScheduleSlot(ctx, run.sched.OrgID, run.sched.ID, run.epoch, group.zone, s.d.Clock.Now())
			if err != nil {
				return s.staleOr(ctx, "complete", err)
			}
		}
	}
	run.result.Outcome = outcomeOf(run.result.Sent, run.result.Refused)
	return nil
}

func outcomeOf(sent, refused int) model.ScheduleRunOutcome {
	switch {
	case refused == 0:
		return model.RunSent
	case sent == 0:
		return model.RunFailed
	default:
		return model.RunPartial
	}
}

// renewIfNeeded renews the lease when half of it is gone or renewEvery sends
// passed; a stale epoch stops the run before the next message.
func (s *Service) renewIfNeeded(ctx context.Context, run *runState) error {
	remaining := run.leaseUntil.Sub(s.d.Clock.Now())
	if remaining > s.d.Lease/2 && run.sinceRenew < renewEvery {
		run.sinceRenew++
		return nil
	}
	until, err := s.d.Schedules.RenewScheduleLease(ctx, run.sched.OrgID, run.sched.ID, run.epoch, s.d.Clock.Now(), s.d.Lease)
	if err != nil {
		return s.staleOr(ctx, "renew", err)
	}
	run.leaseUntil, run.sinceRenew = until, 1
	return nil
}

// sendOne sends one recipient's message. A refusal by a gate (policy,
// suppression, validation) is counted and the run goes on; any other error
// (the send path is unavailable) stops the run so it is retried whole, which
// the idempotency keys make safe.
func (s *Service) sendOne(ctx context.Context, run *runState, principal model.Principal, req *message.SendRequest) error {
	result, err := s.d.Sender.SendScheduled(ctx, principal, req)
	if err != nil {
		var rejection *model.RejectionError
		var invalid *model.ValidationError
		switch {
		case errors.As(err, &rejection):
			run.refuse(string(rejection.Reason))
			return nil
		case errors.As(err, &invalid):
			run.refuse(string(reason.InvalidArgument))
			return nil
		default:
			return fmt.Errorf("schedule: send: %w", err)
		}
	}
	for _, recipient := range result.Recipients {
		if recipient.Status == model.RecipientQueued {
			run.result.Sent++
		} else {
			run.refuse(string(recipient.Reason))
		}
	}
	return nil
}

func (run *runState) refuse(code string) {
	run.result.Refused++
	if run.result.Reason == "" {
		run.result.Reason = code
	}
}

// group is the recipients one slot of a run sends to.
type group struct {
	zone       string
	recipients []model.ScheduleRecipient
}

// dueGroups returns what a run sends: everyone for one_off and cron, and for
// recipient_tz the recipients of each slot that is due and unsent.
func dueGroups(sched *model.Schedule, slots []model.ScheduleSlot, now time.Time) []group {
	if sched.Kind != model.ScheduleRecipientTZ {
		return []group{{recipients: sched.Payload.Recipients}}
	}
	var groups []group
	for _, slot := range slots {
		if !slot.Pending() || slot.DueAt.After(now) {
			continue
		}
		picked := group{zone: slot.Timezone}
		for _, recipient := range sched.Payload.Recipients {
			if effectiveZone(recipient, sched.Timezone) == slot.Timezone {
				picked.recipients = append(picked.recipients, recipient)
			}
		}
		groups = append(groups, picked)
	}
	return groups
}

// runKey is the idempotency key of one recipient's message in one run slot:
// the same schedule, due time, zone and address always give the same key, so
// a repeated run never sends twice. The address is hashed to keep it out of
// logs and ledgers keys.
func runKey(id model.ScheduleID, dueAt time.Time, zone, email string) string {
	sum := sha256.Sum256([]byte(zone + "\x00" + email))
	return "sch-" + string(id) + "-" + strconv.FormatInt(dueAt.Unix(), 10) + "-" + hex.EncodeToString(sum[:8])
}

// finish completes the run with its audit event and records the metrics.
func (s *Service) finish(ctx context.Context, run *runState) (RunResult, error) {
	now := s.d.Clock.Now()
	slots, err := s.d.Schedules.ListScheduleSlots(ctx, run.sched.OrgID, run.sched.ID)
	if err != nil {
		return RunResult{}, fmt.Errorf("schedule: slots: %w", err)
	}
	status, next := afterRun(&run.sched, slots, run.dueAt, now)
	done := model.ScheduleRunCompletion{
		Epoch: run.epoch, At: now, Outcome: run.result.Outcome, Reason: run.result.Reason, Status: status, NextRunAt: next,
	}
	err = s.d.Tx.InTenantTx(ctx, run.sched.OrgID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Schedules.CompleteScheduleRun(ctx, run.sched.OrgID, run.sched.ID, done); err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		_, err := s.d.Audit.RecordService(ctx, tx.Audit, run.sched.OrgID, serviceName,
			audit.Entry{Action: ActionRun, ResultReason: run.result.Reason})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return RunResult{}, s.staleOr(ctx, "complete", err)
	}
	s.metrics.ran(ctx, run.sched.Kind, run.result.Outcome)
	run.result.Status, run.result.NextRunAt = status, next
	return run.result, nil
}

// closeDueSlots completes the due slots of a run that sends nothing (it was
// abandoned or its content is gone), so a recipient_tz schedule does not
// retry them forever.
func (s *Service) closeDueSlots(ctx context.Context, run *runState) error {
	if run.sched.Kind != model.ScheduleRecipientTZ {
		return nil
	}
	slots, err := s.d.Schedules.ListScheduleSlots(ctx, run.sched.OrgID, run.sched.ID)
	if err != nil {
		return fmt.Errorf("schedule: slots: %w", err)
	}
	now := s.d.Clock.Now()
	for _, slot := range slots {
		if slot.Pending() && !slot.DueAt.After(now) {
			if err := s.d.Schedules.CompleteScheduleSlot(ctx, run.sched.OrgID, run.sched.ID, run.epoch, slot.Timezone, now); err != nil {
				return s.staleOr(ctx, "complete", err)
			}
		}
	}
	return nil
}
