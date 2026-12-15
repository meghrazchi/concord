//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr; model.Check* errors are domain validation errors.
package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

func scheduleKey(orgID model.OrgID, id model.ScheduleID) (org, schedule uuid.UUID, err error) {
	if org, err = orgParam(orgID); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if schedule, err = fromModel(id.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, notFound("schedule")
	}
	return org, schedule, nil
}

func toSchedule(row *storedb.Schedule) (model.Schedule, error) {
	var payload model.SchedulePayload
	if err := json.Unmarshal(row.PayloadJson, &payload); err != nil {
		return model.Schedule{}, fmt.Errorf("postgres: schedule payload: %w", errInternal)
	}
	schedule := model.Schedule{
		ID: model.NewScheduleID(model.UUID(row.ID)), OrgID: toOrgID(row.OrgID), DomainID: model.NewDomainID(model.UUID(row.DomainID)),
		Kind: model.ScheduleKind(row.Kind), CronExpr: derefString(row.CronExpr), Timezone: row.Timezone,
		NextRunAt: utc(row.NextRunAt), LeaseEpoch: row.LeaseEpoch, LeaseUntil: optionalTime(row.LeaseUntil),
		RunAttempts: int(row.RunAttempts), CompletedEpoch: row.CompletedEpoch, Status: model.ScheduleStatus(row.Status),
		Payload: payload, RunCount: row.RunCount, LastRunAt: optionalTime(row.LastRunAt),
		LastRunOutcome: model.ScheduleRunOutcome(derefString(row.LastRunOutcome)), LastRunReason: derefString(row.LastRunReason),
		CreatedAt: utc(row.CreatedAt), UpdatedAt: utc(row.UpdatedAt),
	}
	if row.LocalRunAt.Valid {
		schedule.LocalRunAt = row.LocalRunAt.Time.UTC()
	}
	return schedule, nil
}

func toSlot(row *storedb.ScheduleSlot) model.ScheduleSlot {
	slot := model.ScheduleSlot{Timezone: row.Timezone, DueAt: utc(row.DueAt), CompletedAt: optionalTime(row.CompletedAt)}
	if row.CompletedEpoch != nil {
		slot.CompletedEpoch = *row.CompletedEpoch
	}
	return slot
}

// CreateSchedule implements ports.ScheduleStore. A per-organization advisory
// lock, held until the transaction ends, makes the count and the insert
// atomic against concurrent creates. A domain that is not the tenant's fails
// the composite foreign key and is reported as not found.
func (v *view) CreateSchedule(ctx context.Context, orgID model.OrgID, schedule model.Schedule, slots []model.ScheduleSlot) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if err := model.CheckSchedule(orgID, &schedule, slots); err != nil {
		return err
	}
	org, id, err := scheduleKey(orgID, schedule.ID)
	if err != nil {
		return model.Invalid("id", "malformed schedule id")
	}
	domain, err := fromModel(schedule.DomainID.UUID())
	if err != nil {
		return notFound("domain")
	}
	payload, err := json.Marshal(schedule.Payload)
	if err != nil {
		return model.Invalid("payload", "cannot be encoded")
	}
	params := storedb.CreateScheduleParams{
		ID: id, OrgID: org, DomainID: domain, Kind: string(schedule.Kind), CronExpr: nullString(schedule.CronExpr),
		Timezone: schedule.Timezone, NextRunAt: schedule.NextRunAt, PayloadJson: payload,
		CreatedAt: schedule.CreatedAt, UpdatedAt: schedule.UpdatedAt,
	}
	if !schedule.LocalRunAt.IsZero() {
		params.LocalRunAt = pgtype.Timestamp{Time: schedule.LocalRunAt, Valid: true}
	}
	return v.tenantCall(ctx, "create schedule", orgID, true, func(queries *storedb.Queries) error {
		if err := queries.LockOrgSchedules(ctx, "concord.schedules:"+org.String()); err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		n, err := queries.CountUnfinishedSchedules(ctx, org)
		if err != nil {
			return fmt.Errorf("count: %w", err)
		}
		if n >= ports.MaxSchedulesPerOrganization {
			return model.Invalid("schedule", fmt.Sprintf("the organization already has the maximum of %d unfinished schedules", ports.MaxSchedulesPerOrganization))
		}
		if err := queries.CreateSchedule(ctx, params); err != nil {
			return err
		}
		if len(slots) == 0 {
			return nil
		}
		zones, dues := make([]string, len(slots)), make([]time.Time, len(slots))
		for i := range slots {
			zones[i], dues[i] = slots[i].Timezone, slots[i].DueAt
		}
		return queries.CreateScheduleSlots(ctx, storedb.CreateScheduleSlotsParams{OrgID: org, ScheduleID: id, Timezones: zones, DueAts: dues})
	})
}

// GetSchedule implements ports.ScheduleStore.
func (v *view) GetSchedule(ctx context.Context, orgID model.OrgID, id model.ScheduleID) (model.Schedule, error) {
	org, schedule, err := scheduleKey(orgID, id)
	if err != nil {
		return model.Schedule{}, err
	}
	var row storedb.Schedule
	err = v.tenantCall(ctx, "get schedule", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetSchedule(ctx, storedb.GetScheduleParams{OrgID: org, ID: schedule})
		return err
	})
	if err != nil {
		return model.Schedule{}, err
	}
	return toSchedule(&row)
}

// ListSchedules implements ports.ScheduleStore.
func (v *view) ListSchedules(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Schedule], error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.Page[model.Schedule]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.Schedule]{}, err
	}
	var rows []storedb.Schedule
	err = v.tenantCall(ctx, "list schedules", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListSchedules(ctx, storedb.ListSchedulesParams{OrgID: org, BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page)})
		return err
	})
	if err != nil {
		return model.Page[model.Schedule]{}, err
	}
	var decodeErr error
	out := finishPage(rows, page,
		func(r storedb.Schedule) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r storedb.Schedule) model.Schedule {
			schedule, err := toSchedule(&r)
			decodeErr = errors.Join(decodeErr, err)
			return schedule
		})
	return out, decodeErr
}

// ListScheduleSlots implements ports.ScheduleStore.
func (v *view) ListScheduleSlots(ctx context.Context, orgID model.OrgID, id model.ScheduleID) ([]model.ScheduleSlot, error) {
	org, schedule, err := scheduleKey(orgID, id)
	if err != nil {
		return nil, err
	}
	var rows []storedb.ScheduleSlot
	err = v.tenantCall(ctx, "list schedule slots", orgID, false, func(q *storedb.Queries) error {
		if _, err := q.GetSchedule(ctx, storedb.GetScheduleParams{OrgID: org, ID: schedule}); err != nil {
			return err
		}
		rows, err = q.ListScheduleSlots(ctx, storedb.ListScheduleSlotsParams{OrgID: org, ScheduleID: schedule})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.ScheduleSlot, len(rows))
	for i := range rows {
		out[i] = toSlot(&rows[i])
	}
	return out, nil
}

// changeStatus runs one of the status updates; when it matched no row it
// tells a schedule that does not exist from one whose status refuses the
// change.
func (v *view) changeStatus(ctx context.Context, orgID model.OrgID, id model.ScheduleID, operation string, now time.Time,
	update func(q *storedb.Queries, org, id uuid.UUID) (storedb.Schedule, error),
) (model.Schedule, error) {
	org, schedule, err := scheduleKey(orgID, id)
	if err != nil {
		return model.Schedule{}, err
	}
	if err := requireTime("now", now); err != nil {
		return model.Schedule{}, err
	}
	var row storedb.Schedule
	err = v.tenantCall(ctx, operation, orgID, true, func(q *storedb.Queries) error {
		var err error
		row, err = update(q, org, schedule)
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		current, err := q.GetSchedule(ctx, storedb.GetScheduleParams{OrgID: org, ID: schedule})
		if err != nil {
			return err
		}
		return fmt.Errorf("%s a %s schedule: %w", operation, current.Status, model.ErrScheduleState)
	})
	if err != nil {
		return model.Schedule{}, err
	}
	return toSchedule(&row)
}

// PauseSchedule implements ports.ScheduleStore.
func (v *view) PauseSchedule(ctx context.Context, orgID model.OrgID, id model.ScheduleID, now time.Time) (model.Schedule, error) {
	return v.changeStatus(ctx, orgID, id, "pause schedule", now, func(q *storedb.Queries, org, schedule uuid.UUID) (storedb.Schedule, error) {
		return q.PauseSchedule(ctx, storedb.PauseScheduleParams{Now: now, OrgID: org, ID: schedule})
	})
}

// ResumeSchedule implements ports.ScheduleStore.
func (v *view) ResumeSchedule(ctx context.Context, orgID model.OrgID, id model.ScheduleID, nextRunAt, now time.Time) (model.Schedule, error) {
	if err := requireTime("next_run_at", nextRunAt); err != nil {
		return model.Schedule{}, err
	}
	return v.changeStatus(ctx, orgID, id, "resume schedule", now, func(q *storedb.Queries, org, schedule uuid.UUID) (storedb.Schedule, error) {
		return q.ResumeSchedule(ctx, storedb.ResumeScheduleParams{NextRunAt: nextRunAt, Now: now, OrgID: org, ID: schedule})
	})
}

// CancelSchedule implements ports.ScheduleStore.
func (v *view) CancelSchedule(ctx context.Context, orgID model.OrgID, id model.ScheduleID, now time.Time) (model.Schedule, error) {
	return v.changeStatus(ctx, orgID, id, "cancel schedule", now, func(q *storedb.Queries, org, schedule uuid.UUID) (storedb.Schedule, error) {
		return q.CancelSchedule(ctx, storedb.CancelScheduleParams{Now: now, OrgID: org, ID: schedule})
	})
}

// ClaimDueSchedules implements ports.ScheduleStore through the SECURITY
// DEFINER concord_claim_due_schedules (FOR UPDATE SKIP LOCKED: concurrent
// schedulers never claim the same schedule).
func (v *view) ClaimDueSchedules(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]model.ScheduleClaim, error) {
	if lease <= 0 || limit <= 0 {
		return nil, model.Invalid("claim", "lease and limit must be positive")
	}
	if err := requireTime("now", now); err != nil {
		return nil, err
	}
	var rows []storedb.ClaimDueSchedulesRow
	err := v.platformCall(ctx, "claim due schedules", true, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ClaimDueSchedules(ctx, storedb.ClaimDueSchedulesParams{
			ClaimedAt: now, LeaseUntil: now.Add(lease), RowLimit: int64(min(limit, ports.MaxScheduleClaim)),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	claims := make([]model.ScheduleClaim, len(rows))
	for i := range rows {
		row := &rows[i]
		claims[i] = model.ScheduleClaim{
			ID: model.NewScheduleID(model.UUID(row.ID)), OrgID: toOrgID(row.OrgID), Kind: model.ScheduleKind(row.Kind),
			Epoch: row.LeaseEpoch, DueAt: utc(row.NextRunAt), LeaseUntil: optionalTime(row.LeaseUntil), Attempts: int(row.RunAttempts),
		}
	}
	slices.SortFunc(claims, func(a, b model.ScheduleClaim) int { return cmp.Or(a.DueAt.Compare(b.DueAt), cmp.Compare(a.ID, b.ID)) })
	return claims, nil
}

// staleOrMissing explains why a fenced update matched no row: the schedule
// does not exist, or its epoch moved on.
func staleOrMissing(ctx context.Context, q *storedb.Queries, org, schedule uuid.UUID) error {
	if _, err := q.GetSchedule(ctx, storedb.GetScheduleParams{OrgID: org, ID: schedule}); err != nil {
		return err
	}
	return fmt.Errorf("schedule %s: %w", model.NewScheduleID(model.UUID(schedule)), model.ErrLeaseStale)
}

// RenewScheduleLease implements ports.ScheduleStore.
func (v *view) RenewScheduleLease(ctx context.Context, orgID model.OrgID, id model.ScheduleID, epoch int64, now time.Time, lease time.Duration) (time.Time, error) {
	org, schedule, err := scheduleKey(orgID, id)
	if err != nil {
		return time.Time{}, err
	}
	if lease <= 0 {
		return time.Time{}, model.Invalid("lease", "must be positive")
	}
	if err := requireTime("now", now); err != nil {
		return time.Time{}, err
	}
	until := now.Add(lease)
	err = v.tenantCall(ctx, "renew schedule lease", orgID, true, func(q *storedb.Queries) error {
		n, err := q.RenewScheduleLease(ctx, storedb.RenewScheduleLeaseParams{LeaseUntil: &until, Now: now, OrgID: org, ID: schedule, Epoch: epoch})
		if err == nil && n == 0 {
			return staleOrMissing(ctx, q, org, schedule)
		}
		return err
	})
	if err != nil {
		return time.Time{}, err
	}
	return until, nil
}

// CompleteScheduleSlot implements ports.ScheduleStore. The schedule row is
// locked FOR SHARE while its epoch is checked, so a pause or cancel that
// would fence this run out waits until the slot is written.
func (v *view) CompleteScheduleSlot(ctx context.Context, orgID model.OrgID, id model.ScheduleID, epoch int64, timezone string, now time.Time) error {
	org, schedule, err := scheduleKey(orgID, id)
	if err != nil {
		return err
	}
	if err := requireTime("now", now); err != nil {
		return err
	}
	return v.tenantCall(ctx, "complete schedule slot", orgID, true, func(q *storedb.Queries) error {
		locked, err := q.LockScheduleRun(ctx, storedb.LockScheduleRunParams{OrgID: org, ID: schedule})
		if err != nil {
			return err
		}
		if epoch <= 0 || locked.LeaseEpoch != epoch || locked.Status != string(model.ScheduleRunning) {
			return fmt.Errorf("schedule %s: %w", id, model.ErrLeaseStale)
		}
		n, err := q.CompleteScheduleSlot(ctx, storedb.CompleteScheduleSlotParams{Now: now, Epoch: epoch, OrgID: org, ScheduleID: schedule, Timezone: timezone})
		if err == nil && n == 0 {
			return notFound("schedule slot")
		}
		return err
	})
}

// CompleteScheduleRun implements ports.ScheduleStore.
func (v *view) CompleteScheduleRun(ctx context.Context, orgID model.OrgID, id model.ScheduleID, done model.ScheduleRunCompletion) error {
	org, schedule, err := scheduleKey(orgID, id)
	if err != nil {
		return err
	}
	if err := model.CheckScheduleRunCompletion(done); err != nil {
		return err
	}
	outcome := string(done.Outcome)
	return v.tenantCall(ctx, "complete schedule run", orgID, true, func(q *storedb.Queries) error {
		n, err := q.CompleteScheduleRun(ctx, storedb.CompleteScheduleRunParams{
			Status: string(done.Status), NextRunAt: done.NextRunAt, Epoch: done.Epoch, CompletedAt: &done.At, Outcome: &outcome,
			Reason: nullString(done.Reason), OrgID: org, ID: schedule,
		})
		if err != nil || n > 0 {
			return err
		}
		current, err := q.GetSchedule(ctx, storedb.GetScheduleParams{OrgID: org, ID: schedule})
		if err != nil {
			return err
		}
		if current.CompletedEpoch == done.Epoch && current.LeaseEpoch == done.Epoch {
			return nil // already completed under this epoch: a retry
		}
		return fmt.Errorf("schedule %s: %w", id, model.ErrLeaseStale)
	})
}
