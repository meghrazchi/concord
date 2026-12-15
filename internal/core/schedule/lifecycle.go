package schedule

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/cronspec"
)

// Pause stops a schedule from running until it is resumed. A run in flight
// is fenced out: its lease epoch grows, so it commits nothing more. Pausing
// a paused schedule returns it unchanged; a finished one is refused
// (model.ErrScheduleState).
func (s *Service) Pause(ctx context.Context, principal model.Principal, rawID string) (model.Schedule, error) {
	return s.change(ctx, principal, model.ScopeSendTx, rawID, ActionPause, model.SchedulePaused,
		func(ctx context.Context, tx ports.Stores, id model.ScheduleID, now time.Time) (model.Schedule, error) {
			return tx.Schedules.PauseSchedule(ctx, principal.OrgID, id, now)
		})
}

// Cancel ends a schedule for good, fencing out a run in flight like Pause.
// Canceling a canceled schedule returns it unchanged; a completed one is
// refused.
func (s *Service) Cancel(ctx context.Context, principal model.Principal, rawID string) (model.Schedule, error) {
	return s.change(ctx, principal, model.ScopeSendTx, rawID, ActionCancel, model.ScheduleCanceled,
		func(ctx context.Context, tx ports.Stores, id model.ScheduleID, now time.Time) (model.Schedule, error) {
			return tx.Schedules.CancelSchedule(ctx, principal.OrgID, id, now)
		})
}

// Resume makes a paused schedule run again. A cron schedule continues at
// its next match after now; a one_off or recipient_tz schedule keeps its
// time, and is refused (model.ErrScheduleState) when that time passed more
// than ResumeGrace ago, because sending an old message late is a surprise.
// Resuming an active schedule returns it unchanged.
func (s *Service) Resume(ctx context.Context, principal model.Principal, rawID string) (model.Schedule, error) {
	return s.change(ctx, principal, model.ScopeSendTx, rawID, ActionResume, model.ScheduleActive,
		func(ctx context.Context, tx ports.Stores, id model.ScheduleID, now time.Time) (model.Schedule, error) {
			current, err := tx.Schedules.GetSchedule(ctx, principal.OrgID, id)
			if err != nil {
				return model.Schedule{}, err //nolint:wrapcheck // wrapped by change
			}
			next, err := s.resumeAt(ctx, tx, &current, now)
			if err != nil {
				return model.Schedule{}, err
			}
			return tx.Schedules.ResumeSchedule(ctx, principal.OrgID, id, next, now)
		})
}

// resumeAt returns when a resumed schedule is next due.
func (s *Service) resumeAt(ctx context.Context, tx ports.Stores, current *model.Schedule, now time.Time) (time.Time, error) {
	var next time.Time
	switch current.Kind {
	case model.ScheduleCron:
		parsed, err := cronspec.Parse(current.CronExpr)
		zone, zoneErr := cronspec.LoadZone(current.Timezone)
		if err != nil || zoneErr != nil {
			return time.Time{}, model.ErrScheduleState
		}
		due, ok := parsed.Next(now, zone)
		if !ok {
			return time.Time{}, fmt.Errorf("%w: the schedule never fires again", model.ErrScheduleState)
		}
		return storedInstant(due), nil
	case model.ScheduleRecipientTZ:
		slots, err := tx.Schedules.ListScheduleSlots(ctx, current.OrgID, current.ID)
		if err != nil {
			return time.Time{}, err //nolint:wrapcheck // wrapped by change
		}
		for _, slot := range slots {
			if slot.Pending() {
				next = slot.DueAt
				break
			}
		}
	case model.ScheduleOneOff:
		next = current.NextRunAt
	}
	if next.IsZero() || next.Before(now.Add(-ResumeGrace)) {
		return time.Time{}, fmt.Errorf("%w: its time has passed; create a new schedule", model.ErrScheduleState)
	}
	return next, nil
}

type statusChange func(ctx context.Context, tx ports.Stores, id model.ScheduleID, now time.Time) (model.Schedule, error)

// change runs one status transition with its audit event. A schedule that is
// already in the wanted status is returned as is, so a retry is harmless.
func (s *Service) change(ctx context.Context, principal model.Principal, scope model.Scope, rawID, action string, wanted model.ScheduleStatus, apply statusChange) (model.Schedule, error) {
	if err := requireScope(principal, scope); err != nil {
		return model.Schedule{}, err
	}
	id, err := model.ParseScheduleID(rawID)
	if err != nil {
		return model.Schedule{}, fmt.Errorf("schedule: %w", err)
	}
	var changed model.Schedule
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if changed, err = apply(ctx, tx, id, s.d.Clock.Now()); err != nil {
			return err
		}
		_, err = s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: action})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if errors.Is(err, model.ErrScheduleState) {
		if current, getErr := s.d.Schedules.GetSchedule(ctx, principal.OrgID, id); getErr == nil && current.Status == wanted {
			return current, nil
		}
	}
	if err != nil {
		return model.Schedule{}, fmt.Errorf("schedule: %s: %w", action, err)
	}
	return changed, nil
}
