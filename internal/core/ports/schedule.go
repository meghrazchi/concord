package ports

import (
	"context"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// MaxSchedulesPerOrganization bounds the unfinished schedules (active,
// running or paused) of one organization (CreateSchedule enforces it); it
// bounds what one tenant can make the scheduler claim.
const MaxSchedulesPerOrganization = 500

// MaxScheduleClaim bounds one ClaimDueSchedules.
const MaxScheduleClaim = 200

// ScheduleStore persists schedules and hands due ones to concord-scheduler
// under a fencing token. The contract suite is porttest.RunScheduleStoreSuite.
//
// The fencing token is Schedule.LeaseEpoch. Only ClaimDueSchedules and
// PauseSchedule (of a running schedule) and CancelSchedule (likewise) raise
// it. RenewScheduleLease, CompleteScheduleSlot and CompleteScheduleRun name
// the epoch of their claim and change nothing, returning model.ErrLeaseStale,
// unless it is still the schedule's and the schedule is still running (an
// already completed run of the same epoch is the exception, see
// CompleteScheduleRun). A scheduler that stalled past its lease, or a run of
// a schedule that was paused, therefore commits nothing.
type ScheduleStore interface {
	// CreateSchedule stores s (active, never claimed) in orgID with its
	// slots (recipient_tz schedules only; see model.CheckSchedule).
	// Errors: ErrNotFound when the domain is not the organization's;
	// ErrInvalid (model.CheckSchedule) or when the organization already has
	// MaxSchedulesPerOrganization unfinished schedules; ErrConflict when the
	// ID exists.
	CreateSchedule(ctx context.Context, orgID model.OrgID, s model.Schedule, slots []model.ScheduleSlot) error
	// GetSchedule returns one schedule of orgID. Errors: ErrNotFound.
	GetSchedule(ctx context.Context, orgID model.OrgID, id model.ScheduleID) (model.Schedule, error)
	// ListSchedules returns orgID's schedules, newest first.
	ListSchedules(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Schedule], error)
	// ListScheduleSlots returns the slots of a schedule ordered by DueAt and
	// zone. Errors: ErrNotFound.
	ListScheduleSlots(ctx context.Context, orgID model.OrgID, id model.ScheduleID) ([]model.ScheduleSlot, error)
	// PauseSchedule pauses an active or running schedule at now. A running
	// one is fenced out: its LeaseEpoch grows and its lease ends, so the
	// run in flight cannot complete. Errors: ErrNotFound;
	// ErrScheduleState when the schedule is paused or finished.
	PauseSchedule(ctx context.Context, orgID model.OrgID, id model.ScheduleID, now time.Time) (model.Schedule, error)
	// ResumeSchedule makes a paused schedule active with NextRunAt set to
	// nextRunAt. Errors: ErrNotFound; ErrScheduleState when it is not paused.
	ResumeSchedule(ctx context.Context, orgID model.OrgID, id model.ScheduleID, nextRunAt, now time.Time) (model.Schedule, error)
	// CancelSchedule ends an active, running or paused schedule for good;
	// a running one is fenced out like PauseSchedule does. Errors:
	// ErrNotFound; ErrScheduleState when it is already finished.
	CancelSchedule(ctx context.Context, orgID model.OrgID, id model.ScheduleID, now time.Time) (model.Schedule, error)
	// ClaimDueSchedules leases up to limit (at most MaxScheduleClaim)
	// schedules that are due at now: active with NextRunAt not after now, or
	// running with a lease that ended. It sets them running, raises each
	// LeaseEpoch by one, sets LeaseUntil to now+lease and adds one to
	// RunAttempts, oldest due first. Concurrent claims never return the same
	// schedule while its lease runs. It serves concord-scheduler, a platform
	// worker, and spans every organization (inside InTenantTx it only sees
	// that organization's schedules). Errors: ErrInvalid for limit <= 0,
	// lease <= 0 or a zero now.
	ClaimDueSchedules(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]model.ScheduleClaim, error)
	// RenewScheduleLease extends the lease of a claim to now+lease and
	// returns the new end. Errors: ErrNotFound; ErrLeaseStale.
	RenewScheduleLease(ctx context.Context, orgID model.OrgID, id model.ScheduleID, epoch int64, now time.Time, lease time.Duration) (time.Time, error)
	// CompleteScheduleSlot marks the slot of timezone sent at now under
	// epoch. Completing a completed slot changes nothing. Errors:
	// ErrNotFound (no such schedule or slot); ErrLeaseStale.
	CompleteScheduleSlot(ctx context.Context, orgID model.OrgID, id model.ScheduleID, epoch int64, timezone string, now time.Time) error
	// CompleteScheduleRun ends the run of a claim (model.ScheduleRunCompletion):
	// status, NextRunAt, the last-run fields, RunCount+1, RunAttempts reset,
	// LeaseUntil cleared and CompletedEpoch set to the epoch. Completing a
	// run whose epoch is already CompletedEpoch changes nothing and succeeds,
	// so a retry after a lost answer is safe. Errors: ErrNotFound;
	// ErrLeaseStale; ErrInvalid (model.CheckScheduleRunCompletion).
	CompleteScheduleRun(ctx context.Context, orgID model.OrgID, id model.ScheduleID, done model.ScheduleRunCompletion) error
}

// ScheduleLocker is the first line of defense of the fencing design
// (ARCHITECTURE.md section 4.5): a short-lived exclusive lock per schedule in
// a shared store (Valkey), so two executions of one schedule rarely overlap.
// It is not the authority: the schedule's lease epoch in PostgreSQL is, and a
// lock lost to expiry or a failover only means the epoch check decides. The
// contract suite is porttest.RunScheduleLockerSuite.
type ScheduleLocker interface {
	// Acquire takes the lock of key for owner for ttl. It reports false,
	// without error, when another owner holds it; the same owner may acquire
	// again (and extend the lock). Errors: ErrUnavailable; ErrInvalid for an
	// empty key or owner or a ttl <= 0.
	Acquire(ctx context.Context, key, owner string, ttl time.Duration) (bool, error)
	// Release frees the lock when owner still holds it; releasing a lock
	// another owner holds or that expired is not an error.
	Release(ctx context.Context, key, owner string) error
}
