package memory

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// scheduleTables are the schedules and the progress of their time-zone
// slots, keyed by schedule.
type scheduleTables struct {
	schedules map[model.ScheduleID]model.Schedule
	slots     map[model.ScheduleID][]model.ScheduleSlot
}

func newScheduleTables() scheduleTables {
	return scheduleTables{schedules: map[model.ScheduleID]model.Schedule{}, slots: map[model.ScheduleID][]model.ScheduleSlot{}}
}

func (t scheduleTables) clone() scheduleTables {
	out := scheduleTables{schedules: make(map[model.ScheduleID]model.Schedule, len(t.schedules)), slots: make(map[model.ScheduleID][]model.ScheduleSlot, len(t.slots))}
	for id := range t.schedules {
		out.schedules[id] = cloneSchedule(t.schedules[id])
	}
	maps.Copy(out.slots, t.slots)
	for id, slots := range out.slots {
		out.slots[id] = slices.Clone(slots)
	}
	return out
}

func cloneSchedule(s model.Schedule) model.Schedule {
	s.Payload.Recipients = slices.Clone(s.Payload.Recipients)
	s.Payload.Tags = slices.Clone(s.Payload.Tags)
	s.Payload.Variables = maps.Clone(s.Payload.Variables)
	return s
}

// removeDomainSchedules deletes the schedules of a domain with their slots,
// like the foreign key with ON DELETE CASCADE does. s.mu must be held.
func (s *view) removeDomainSchedules(id model.DomainID) {
	for scheduleID := range s.sched.schedules {
		if s.sched.schedules[scheduleID].DomainID == id {
			delete(s.sched.schedules, scheduleID)
			delete(s.sched.slots, scheduleID)
		}
	}
}

// removeOrganizationSchedules deletes the schedules of an organization.
// s.mu must be held.
func (s *view) removeOrganizationSchedules(id model.OrgID) {
	for scheduleID := range s.sched.schedules {
		if s.sched.schedules[scheduleID].OrgID == id {
			delete(s.sched.schedules, scheduleID)
			delete(s.sched.slots, scheduleID)
		}
	}
}

// schedule must be called with s.mu held.
func (s *view) schedule(orgID model.OrgID, id model.ScheduleID) (model.Schedule, error) {
	schedule, ok := s.sched.schedules[id]
	if !ok || schedule.OrgID != orgID {
		return model.Schedule{}, notFound("schedule")
	}
	return schedule, nil
}

// CreateSchedule implements ports.ScheduleStore.
func (s *view) CreateSchedule(ctx context.Context, orgID model.OrgID, schedule model.Schedule, slots []model.ScheduleSlot) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := model.CheckSchedule(orgID, &schedule, slots); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return err
	}
	if _, err := s.domain(orgID, schedule.DomainID); err != nil {
		return err
	}
	if _, dup := s.sched.schedules[schedule.ID]; dup {
		return conflict("schedule id")
	}
	unfinished := 0
	for id := range s.sched.schedules {
		if other := s.sched.schedules[id]; other.OrgID == orgID && !other.Status.Finished() {
			unfinished++
		}
	}
	if unfinished >= ports.MaxSchedulesPerOrganization {
		return fmt.Errorf("memory: %w", model.Invalid("schedule", fmt.Sprintf("the organization already has the maximum of %d unfinished schedules", ports.MaxSchedulesPerOrganization)))
	}
	s.sched.schedules[schedule.ID] = cloneSchedule(schedule)
	if len(slots) > 0 {
		s.sched.slots[schedule.ID] = slices.Clone(slots)
	}
	return nil
}

// GetSchedule implements ports.ScheduleStore.
func (s *view) GetSchedule(ctx context.Context, orgID model.OrgID, id model.ScheduleID) (model.Schedule, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Schedule{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	schedule, err := s.schedule(orgID, id)
	if err != nil {
		return model.Schedule{}, err
	}
	return cloneSchedule(schedule), nil
}

// ListSchedules implements ports.ScheduleStore.
func (s *view) ListSchedules(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Schedule], error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Page[model.Schedule]{}, err
	}
	s.mu.RLock()
	var items []model.Schedule
	for id := range s.sched.schedules {
		if schedule := s.sched.schedules[id]; schedule.OrgID == orgID {
			items = append(items, cloneSchedule(schedule))
		}
	}
	s.mu.RUnlock()
	return paginate(items, func(schedule model.Schedule) sortKey { return sortKey{t: schedule.CreatedAt, id: string(schedule.ID)} }, true, page)
}

// ListScheduleSlots implements ports.ScheduleStore.
func (s *view) ListScheduleSlots(ctx context.Context, orgID model.OrgID, id model.ScheduleID) ([]model.ScheduleSlot, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, err := s.schedule(orgID, id); err != nil {
		return nil, err
	}
	slots := slices.Clone(s.sched.slots[id])
	slices.SortFunc(slots, func(a, b model.ScheduleSlot) int {
		return cmp.Or(a.DueAt.Compare(b.DueAt), cmp.Compare(a.Timezone, b.Timezone))
	})
	if slots == nil {
		slots = []model.ScheduleSlot{}
	}
	return slots, nil
}

// fenceOut ends the claim of a running schedule: a later completion under
// the old epoch is stale. s.mu must be held.
func fenceOut(schedule *model.Schedule) {
	if schedule.Status == model.ScheduleRunning {
		schedule.LeaseEpoch++
		schedule.LeaseUntil = time.Time{}
		schedule.RunAttempts = 0
	}
}

// PauseSchedule implements ports.ScheduleStore.
func (s *view) PauseSchedule(ctx context.Context, orgID model.OrgID, id model.ScheduleID, now time.Time) (model.Schedule, error) {
	return s.changeStatus(ctx, orgID, id, now, func(schedule *model.Schedule) error {
		if schedule.Status != model.ScheduleActive && schedule.Status != model.ScheduleRunning {
			return fmt.Errorf("memory: pause a %s schedule: %w", schedule.Status, model.ErrScheduleState)
		}
		fenceOut(schedule)
		schedule.Status = model.SchedulePaused
		return nil
	})
}

// ResumeSchedule implements ports.ScheduleStore.
func (s *view) ResumeSchedule(ctx context.Context, orgID model.OrgID, id model.ScheduleID, nextRunAt, now time.Time) (model.Schedule, error) {
	if err := requireTime("next_run_at", nextRunAt); err != nil {
		return model.Schedule{}, err
	}
	return s.changeStatus(ctx, orgID, id, now, func(schedule *model.Schedule) error {
		if schedule.Status != model.SchedulePaused {
			return fmt.Errorf("memory: resume a %s schedule: %w", schedule.Status, model.ErrScheduleState)
		}
		schedule.Status = model.ScheduleActive
		schedule.NextRunAt = nextRunAt
		return nil
	})
}

// CancelSchedule implements ports.ScheduleStore.
func (s *view) CancelSchedule(ctx context.Context, orgID model.OrgID, id model.ScheduleID, now time.Time) (model.Schedule, error) {
	return s.changeStatus(ctx, orgID, id, now, func(schedule *model.Schedule) error {
		if schedule.Status.Finished() {
			return fmt.Errorf("memory: cancel a %s schedule: %w", schedule.Status, model.ErrScheduleState)
		}
		fenceOut(schedule)
		schedule.Status = model.ScheduleCanceled
		return nil
	})
}

func (s *view) changeStatus(ctx context.Context, orgID model.OrgID, id model.ScheduleID, now time.Time, change func(*model.Schedule) error) (model.Schedule, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Schedule{}, err
	}
	if err := requireTime("now", now); err != nil {
		return model.Schedule{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	schedule, err := s.schedule(orgID, id)
	if err != nil {
		return model.Schedule{}, err
	}
	if err := change(&schedule); err != nil {
		return model.Schedule{}, err
	}
	schedule.UpdatedAt = now
	s.sched.schedules[id] = schedule
	return cloneSchedule(schedule), nil
}

// ClaimDueSchedules implements ports.ScheduleStore.
func (s *view) ClaimDueSchedules(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]model.ScheduleClaim, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if lease <= 0 || limit <= 0 {
		return nil, model.Invalid("claim", "lease and limit must be positive")
	}
	if err := requireTime("now", now); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []model.Schedule
	for id := range s.sched.schedules {
		schedule := s.sched.schedules[id]
		if s.scope(schedule.OrgID) != nil {
			continue
		}
		active := schedule.Status == model.ScheduleActive && !schedule.NextRunAt.After(now)
		abandoned := schedule.Status == model.ScheduleRunning && !schedule.LeaseUntil.After(now)
		if active || abandoned {
			due = append(due, schedule)
		}
	}
	slices.SortFunc(due, func(a, b model.Schedule) int {
		return cmp.Or(a.NextRunAt.Compare(b.NextRunAt), cmp.Compare(a.ID, b.ID))
	})
	claims := make([]model.ScheduleClaim, 0, min(limit, len(due)))
	for i := range due[:min(min(limit, ports.MaxScheduleClaim), len(due))] {
		schedule := due[i]
		schedule.Status = model.ScheduleRunning
		schedule.LeaseEpoch++
		schedule.LeaseUntil = now.Add(lease)
		schedule.RunAttempts++
		schedule.UpdatedAt = now
		s.sched.schedules[schedule.ID] = schedule
		claims = append(claims, model.ScheduleClaim{
			ID: schedule.ID, OrgID: schedule.OrgID, Kind: schedule.Kind, Epoch: schedule.LeaseEpoch,
			DueAt: schedule.NextRunAt, LeaseUntil: schedule.LeaseUntil, Attempts: schedule.RunAttempts,
		})
	}
	return claims, nil
}

// fenced returns the schedule when epoch is still the claim that is running
// it. s.mu must be held.
func (s *view) fenced(orgID model.OrgID, id model.ScheduleID, epoch int64) (model.Schedule, error) {
	schedule, err := s.schedule(orgID, id)
	if err != nil {
		return model.Schedule{}, err
	}
	if epoch <= 0 || schedule.LeaseEpoch != epoch || schedule.Status != model.ScheduleRunning {
		return model.Schedule{}, fmt.Errorf("memory: schedule %s: %w", id, model.ErrLeaseStale)
	}
	return schedule, nil
}

// RenewScheduleLease implements ports.ScheduleStore.
func (s *view) RenewScheduleLease(ctx context.Context, orgID model.OrgID, id model.ScheduleID, epoch int64, now time.Time, lease time.Duration) (time.Time, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return time.Time{}, err
	}
	if lease <= 0 {
		return time.Time{}, model.Invalid("lease", "must be positive")
	}
	if err := requireTime("now", now); err != nil {
		return time.Time{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	schedule, err := s.fenced(orgID, id, epoch)
	if err != nil {
		return time.Time{}, err
	}
	schedule.LeaseUntil = now.Add(lease)
	schedule.UpdatedAt = now
	s.sched.schedules[id] = schedule
	return schedule.LeaseUntil, nil
}

// CompleteScheduleSlot implements ports.ScheduleStore.
func (s *view) CompleteScheduleSlot(ctx context.Context, orgID model.OrgID, id model.ScheduleID, epoch int64, timezone string, now time.Time) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := requireTime("now", now); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.fenced(orgID, id, epoch); err != nil {
		return err
	}
	slots := s.sched.slots[id]
	for i := range slots {
		if slots[i].Timezone != timezone {
			continue
		}
		if slots[i].Pending() {
			slots[i].CompletedAt, slots[i].CompletedEpoch = now, epoch
		}
		return nil
	}
	return notFound("schedule slot")
}

// CompleteScheduleRun implements ports.ScheduleStore.
func (s *view) CompleteScheduleRun(ctx context.Context, orgID model.OrgID, id model.ScheduleID, done model.ScheduleRunCompletion) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := model.CheckScheduleRunCompletion(done); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	schedule, err := s.schedule(orgID, id)
	if err != nil {
		return err
	}
	if schedule.CompletedEpoch == done.Epoch && schedule.LeaseEpoch == done.Epoch {
		return nil // already completed under this epoch: a retry
	}
	if schedule, err = s.fenced(orgID, id, done.Epoch); err != nil {
		return err
	}
	schedule.Status = done.Status
	schedule.NextRunAt = done.NextRunAt
	schedule.LeaseUntil = time.Time{}
	schedule.RunAttempts = 0
	schedule.CompletedEpoch = done.Epoch
	schedule.RunCount++
	schedule.LastRunAt, schedule.LastRunOutcome, schedule.LastRunReason = done.At, done.Outcome, done.Reason
	schedule.UpdatedAt = done.At
	s.sched.schedules[id] = schedule
	return nil
}
