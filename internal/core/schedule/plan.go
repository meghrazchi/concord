package schedule

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/cronspec"
)

// wallOf copies the date and clock fields of t into a UTC time: the form in
// which a local date and time is stored (model.Schedule.LocalRunAt).
func wallOf(t time.Time) time.Time {
	year, month, day := t.Date()
	hour, minute, second := t.Clock()
	return time.Date(year, month, day, hour, minute, second, 0, time.UTC)
}

func jsonOf(v any) ([]byte, error) { return json.Marshal(v) } //nolint:wrapcheck // the caller only checks for failure

// storedInstant rounds an instant to what PostgreSQL stores.
func storedInstant(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

// windowProblem says why an instant may not be scheduled: already past
// (beyond a small grace) or more than MaxHorizon ahead. It is empty when the
// instant is fine.
func windowProblem(at, now time.Time) string {
	switch {
	case at.Before(now.Add(-PastGrace)):
		return "is in the past"
	case at.After(now.Add(MaxHorizon)):
		return "is more than a year ahead"
	default:
		return ""
	}
}

// planCreate checks the timing fields that belong to in.Kind and returns
// when the schedule first runs and its slots.
func planCreate(in *CreateInput, zoneName string, zone *time.Location, payload *model.SchedulePayload, now time.Time) (plan, error) {
	switch in.Kind {
	case model.ScheduleOneOff:
		return planOneOff(in, now)
	case model.ScheduleCron:
		return planCron(in, zone, now)
	case model.ScheduleRecipientTZ:
		if in.LocalRunAt.IsZero() || in.CronExpr != "" || !in.RunAt.IsZero() {
			return plan{}, model.Invalid("local_run_at", "a recipient_tz schedule takes local_run_at, and no run_at or cron_expr")
		}
		return planSlots(wallOf(in.LocalRunAt), zoneName, payload, now)
	default:
		return plan{}, model.Invalid("kind", "must be one_off, cron or recipient_tz")
	}
}

func planOneOff(in *CreateInput, now time.Time) (plan, error) {
	if in.CronExpr != "" || !in.LocalRunAt.IsZero() || in.RunAt.IsZero() {
		return plan{}, model.Invalid("run_at", "a one_off schedule takes run_at, and no cron_expr or local_run_at")
	}
	if problem := windowProblem(in.RunAt, now); problem != "" {
		return plan{}, model.Invalid("run_at", problem)
	}
	return plan{nextRunAt: storedInstant(in.RunAt)}, nil
}

func planCron(in *CreateInput, zone *time.Location, now time.Time) (plan, error) {
	if in.CronExpr == "" || !in.RunAt.IsZero() || !in.LocalRunAt.IsZero() {
		return plan{}, model.Invalid("cron_expr", "a cron schedule takes cron_expr, and no run_at or local_run_at")
	}
	parsed, err := cronspec.Parse(in.CronExpr)
	if err != nil {
		return plan{}, model.Invalid("cron_expr", "must be five cron fields: minute hour day-of-month month day-of-week")
	}
	next, ok := parsed.Next(now, zone)
	if !ok {
		return plan{}, model.Invalid("cron_expr", "never fires")
	}
	return plan{nextRunAt: storedInstant(next), cronExpr: parsed.String()}, nil
}

// planSlots creates one slot per time zone of the recipients: the instant
// that zone's wall clock shows local. A zone where that moment is already
// past (beyond the grace) refuses the schedule, so no recipient is ever sent
// at a surprising hour.
func planSlots(local time.Time, defaultZone string, payload *model.SchedulePayload, now time.Time) (plan, error) {
	var slots []model.ScheduleSlot
	for _, recipient := range payload.Recipients {
		name := cmpOr(recipient.Timezone, defaultZone)
		if slices.ContainsFunc(slots, func(slot model.ScheduleSlot) bool { return slot.Timezone == name }) {
			continue
		}
		zone, err := cronspec.LoadZone(name)
		if err != nil {
			return plan{}, model.Invalid("payload.recipients", "a recipient has an unknown time zone")
		}
		due := storedInstant(cronspec.ResolveWall(local, zone))
		if problem := windowProblem(due, now); problem != "" {
			return plan{}, model.Invalid("local_run_at", problem+" in "+name)
		}
		slots = append(slots, model.ScheduleSlot{Timezone: name, DueAt: due})
	}
	slices.SortFunc(slots, func(a, b model.ScheduleSlot) int {
		if c := a.DueAt.Compare(b.DueAt); c != 0 {
			return c
		}
		return compareStrings(a.Timezone, b.Timezone)
	})
	return plan{nextRunAt: slots[0].DueAt, slots: slots}, nil
}

func cmpOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// effectiveZone is the time zone a recipient is sent in.
func effectiveZone(recipient model.ScheduleRecipient, scheduleZone string) string {
	return cmpOr(recipient.Timezone, scheduleZone)
}

// afterRun returns the status and next due time of a schedule whose run due
// at dueAt has finished at now. slots are the schedule's slots after the
// run's slots were completed.
func afterRun(schedule *model.Schedule, slots []model.ScheduleSlot, dueAt, now time.Time) (model.ScheduleStatus, time.Time) {
	switch schedule.Kind {
	case model.ScheduleCron:
		parsed, err := cronspec.Parse(schedule.CronExpr)
		zone, zoneErr := cronspec.LoadZone(schedule.Timezone)
		if err != nil || zoneErr != nil {
			return model.ScheduleCompleted, dueAt
		}
		// A run that was late skips the firings it missed: the next one is
		// the first after now, not after the due time.
		next, ok := parsed.Next(storedInstant(maxTime(now, dueAt)), zone)
		if !ok {
			return model.ScheduleCompleted, dueAt
		}
		return model.ScheduleActive, storedInstant(next)
	case model.ScheduleRecipientTZ:
		for _, slot := range slots {
			if slot.Pending() {
				return model.ScheduleActive, slot.DueAt
			}
		}
		return model.ScheduleCompleted, dueAt
	case model.ScheduleOneOff:
		return model.ScheduleCompleted, dueAt
	default:
		return model.ScheduleCompleted, dueAt
	}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
