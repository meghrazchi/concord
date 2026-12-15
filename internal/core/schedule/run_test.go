package schedule_test

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/schedule"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestExecuteSendsOneMessagePerRecipientAndCompletes(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created := env.createOneOff(start.Add(time.Minute), "a@example.org", "b@example.org")
	env.clock.Advance(time.Minute)
	claim := env.claimOne()

	result, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)

	require.NoError(t, err)
	assert.Equal(t, model.RunSent, result.Outcome)
	assert.Equal(t, 2, result.Sent)
	assert.Equal(t, model.ScheduleCompleted, result.Status)
	assert.ElementsMatch(t, []string{"a@example.org", "b@example.org"}, env.sender.recipients())
	done, err := env.svc.Get(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)
	assert.Equal(t, model.ScheduleCompleted, done.Status)
	assert.Equal(t, int64(1), done.RunCount)
	assert.Equal(t, model.RunSent, done.LastRunOutcome)
}

func TestExecuteTwiceUnderOneEpochSendsOnce(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.createOneOff(start, "a@example.org")
	claim := env.claimOne()

	first, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)
	require.NoError(t, err)
	second, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)

	require.NoError(t, err)
	assert.Equal(t, first.Outcome, second.Outcome)
	assert.Equal(t, 1, env.sender.calls)
}

func TestExecuteRejectsAStaleEpochAfterPause(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created := env.createOneOff(start, "a@example.org")
	claim := env.claimOne()
	_, err := env.svc.Pause(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)

	_, err = env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)

	require.ErrorIs(t, err, model.ErrLeaseStale)
	assert.Zero(t, env.sender.calls)
	_, err = env.svc.Renew(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)
	require.ErrorIs(t, err, model.ErrLeaseStale)
}

func TestAStalledSchedulerCannotRunAfterItsLeaseWasReclaimed(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.createOneOff(start, "a@example.org", "b@example.org")
	stalled := env.claimOne()

	// The first scheduler stalls past its lease; a second one claims the schedule.
	env.clock.Advance(schedule.DefaultLease + time.Second)
	healthy := env.claimOne()
	require.Greater(t, healthy.Epoch, stalled.Epoch)

	result, err := env.svc.Execute(t.Context(), healthy.OrgID, string(healthy.ID), healthy.Epoch)
	require.NoError(t, err)
	assert.Equal(t, model.RunSent, result.Outcome)

	// The stalled one wakes up and finds its epoch rejected, whether the run is finished or not.
	_, err = env.svc.Execute(t.Context(), stalled.OrgID, string(stalled.ID), stalled.Epoch)
	require.ErrorIs(t, err, model.ErrLeaseStale)
	_, err = env.svc.Renew(t.Context(), stalled.OrgID, string(stalled.ID), stalled.Epoch)
	require.ErrorIs(t, err, model.ErrLeaseStale)
	assert.Equal(t, 2, env.sender.acceptedCount())
	assert.Equal(t, 2, env.sender.calls, "no message was sent twice")
}

func TestARunThatFailedHalfwayIsRepeatedWithoutDuplicates(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.createOneOff(start, "a@example.org", "b@example.org", "c@example.org")
	env.sender.failWith = func(_ int, to string) error {
		if to == "c@example.org" {
			return model.ErrUnavailable
		}
		return nil
	}
	first := env.claimOne()

	_, err := env.svc.Execute(t.Context(), first.OrgID, string(first.ID), first.Epoch)
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Equal(t, 2, env.sender.acceptedCount())

	env.sender.failWith = nil
	env.clock.Advance(schedule.DefaultLease + time.Second)
	second := env.claimOne()
	result, err := env.svc.Execute(t.Context(), second.OrgID, string(second.ID), second.Epoch)

	require.NoError(t, err)
	assert.Equal(t, 3, result.Sent)
	assert.Equal(t, 3, env.sender.acceptedCount(), "the repeat replays the keys it already used")
}

func TestARunIsAbandonedAfterTooManyAttempts(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created := env.createOneOff(start, "a@example.org")
	env.sender.failWith = func(int, string) error { return model.ErrUnavailable }

	var result schedule.RunResult
	for attempt := 1; attempt <= model.MaxScheduleRunAttempts+1; attempt++ {
		claim := env.claimOne()
		var err error
		result, err = env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)
		if attempt <= model.MaxScheduleRunAttempts {
			require.ErrorIs(t, err, model.ErrUnavailable)
		} else {
			require.NoError(t, err)
		}
		env.clock.Advance(schedule.DefaultLease + time.Second)
	}

	assert.Equal(t, model.RunAbandoned, result.Outcome)
	got, err := env.svc.Get(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)
	assert.Equal(t, model.ScheduleCompleted, got.Status)
	assert.Equal(t, string(reason.Unavailable), got.LastRunReason)
}

func TestRefusedRecipientsMakeThePartialAndFailedOutcomes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		refuse  map[string]bool
		outcome model.ScheduleRunOutcome
		sent    int
	}{
		{"one refused", map[string]bool{"b@example.org": true}, model.RunPartial, 1},
		{"all refused", map[string]bool{"a@example.org": true, "b@example.org": true}, model.RunFailed, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newFixture(t)
			env.createOneOff(start, "a@example.org", "b@example.org")
			env.sender.failWith = func(_ int, to string) error {
				if tc.refuse[to] {
					return model.Reject(reason.Suppressed, "suppressed")
				}
				return nil
			}
			claim := env.claimOne()

			result, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)

			require.NoError(t, err)
			assert.Equal(t, tc.outcome, result.Outcome)
			assert.Equal(t, tc.sent, result.Sent)
			assert.Equal(t, string(reason.Suppressed), result.Reason)
		})
	}
}

func TestAValidationRefusalIsCountedNotFatal(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.createOneOff(start, "a@example.org")
	env.sender.failWith = func(int, string) error { return model.Invalid("to", "bad") }
	claim := env.claimOne()

	result, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)

	require.NoError(t, err)
	assert.Equal(t, model.RunFailed, result.Outcome)
	assert.Equal(t, string(reason.InvalidArgument), result.Reason)
}

func TestCronRunContinuesAfterTheNextMatchNotTheMissedOnes(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created, err := env.svc.Create(t.Context(), ownerA(), schedule.CreateInput{
		DomainID: string(domainA), Kind: model.ScheduleCron, CronExpr: "0 * * * *", Payload: payloadTo("a@example.org"),
	})
	require.NoError(t, err)
	assert.Equal(t, start.Add(time.Hour), created.NextRunAt)

	// The scheduler was down for three hours: one run, not four.
	env.clock.Set(start.Add(3*time.Hour + 10*time.Minute))
	claim := env.claimOne()
	result, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)

	require.NoError(t, err)
	assert.Equal(t, model.ScheduleActive, result.Status)
	assert.Equal(t, start.Add(4*time.Hour), result.NextRunAt)
	assert.Equal(t, 1, env.sender.calls)
	claims, err := env.svc.ClaimDue(t.Context(), 10)
	require.NoError(t, err)
	assert.Empty(t, claims)
}

func TestCronAcrossTheFallBackHourRunsOncePerDay(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.clock.Set(time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC)) // 00:00 EDT, before the 01:30 that happens twice
	created, err := env.svc.Create(t.Context(), ownerA(), schedule.CreateInput{
		DomainID: string(domainA), Kind: model.ScheduleCron, CronExpr: "30 1 * * *", Timezone: "America/New_York", Payload: payloadTo("a@example.org"),
	})
	require.NoError(t, err)
	firstOccurrence := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)
	assert.Equal(t, firstOccurrence, created.NextRunAt)

	env.clock.Set(firstOccurrence)
	claim := env.claimOne()
	result, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)
	require.NoError(t, err)

	// The second 01:30 (06:30 UTC) is skipped: the next run is the next day's.
	assert.Equal(t, time.Date(2026, 11, 2, 6, 30, 0, 0, time.UTC), result.NextRunAt)
}

func TestRecipientTimeZoneRunsSendEachZoneAtItsOwnTime(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	payload := payloadTo("kiri@example.org", "berlin@example.org", "la@example.org")
	payload.Recipients[0].Timezone = "Pacific/Kiritimati"
	payload.Recipients[1].Timezone = "Europe/Berlin"
	payload.Recipients[2].Timezone = "America/Los_Angeles"
	created, err := env.svc.Create(t.Context(), ownerA(), schedule.CreateInput{
		DomainID: string(domainA), Kind: model.ScheduleRecipientTZ, LocalRunAt: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), Payload: payload,
	})
	require.NoError(t, err)

	steps := []struct {
		at    time.Time
		sent  []string
		state model.ScheduleStatus
	}{
		{time.Date(2026, 12, 19, 19, 0, 0, 0, time.UTC), []string{"kiri@example.org"}, model.ScheduleActive},
		{time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC), []string{"kiri@example.org", "berlin@example.org"}, model.ScheduleActive},
		{time.Date(2026, 12, 20, 17, 0, 0, 0, time.UTC), []string{"kiri@example.org", "berlin@example.org", "la@example.org"}, model.ScheduleCompleted},
	}
	for _, step := range steps {
		env.clock.Set(step.at)
		claim := env.claimOne()
		result, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)
		require.NoError(t, err)
		assert.Equal(t, step.state, result.Status)
		assert.ElementsMatch(t, step.sent, env.sender.recipients())
	}
	got, err := env.svc.Get(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)
	assert.Equal(t, int64(3), got.RunCount)
}

func TestRecipientTimeZoneSlotsAreSentOnceEvenWhenTheRunRepeats(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	payload := payloadTo("kiri@example.org", "berlin@example.org")
	payload.Recipients[0].Timezone = "Pacific/Kiritimati"
	payload.Recipients[1].Timezone = "Europe/Berlin"
	_, err := env.svc.Create(t.Context(), ownerA(), schedule.CreateInput{
		DomainID: string(domainA), Kind: model.ScheduleRecipientTZ, LocalRunAt: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), Payload: payload,
	})
	require.NoError(t, err)
	env.clock.Set(time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)) // both slots are due
	first := env.claimOne()
	env.sender.failWith = func(call int, _ string) error {
		if call == 2 {
			return model.ErrUnavailable
		}
		return nil
	}
	_, err = env.svc.Execute(t.Context(), first.OrgID, string(first.ID), first.Epoch)
	require.ErrorIs(t, err, model.ErrUnavailable)

	env.clock.Advance(schedule.DefaultLease + time.Second)
	second := env.claimOne()
	_, err = env.svc.Execute(t.Context(), second.OrgID, string(second.ID), second.Epoch)

	require.NoError(t, err)
	assert.Equal(t, 2, env.sender.acceptedCount())
	assert.Equal(t, 3, env.sender.calls, "the completed slot was not sent again")
}

func TestTwoSchedulersClaimingTogetherNeverShareASchedule(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	const schedules = 12
	for range schedules {
		env.createOneOff(start, "a@example.org")
	}
	var mu sync.Mutex
	seen := map[model.ScheduleID]int{}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			claims, err := env.svc.ClaimDue(context.Background(), 5)
			if err != nil {
				t.Errorf("claim: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, claim := range claims {
				seen[claim.ID]++
			}
		})
	}
	wg.Wait()

	assert.Len(t, seen, schedules)
	for id, times := range seen {
		assert.Equal(t, 1, times, "schedule %s was claimed more than once", id)
	}
}

func TestALockHeldByAnotherSchedulerIsTreatedAsStale(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created := env.createOneOff(start, "a@example.org")
	claim := env.claimOne()
	held, err := env.locker.Acquire(t.Context(), string(created.ID), "other-scheduler", time.Minute)
	require.NoError(t, err)
	require.True(t, held)

	_, err = env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)

	require.ErrorIs(t, err, model.ErrLeaseStale)
	assert.Zero(t, env.sender.calls)
}

func TestTheLockIsReleasedAfterARun(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created := env.createOneOff(start, "a@example.org")
	claim := env.claimOne()
	_, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)
	require.NoError(t, err)

	free, err := env.locker.Acquire(t.Context(), string(created.ID), "someone", time.Minute)

	require.NoError(t, err)
	assert.True(t, free)
}

type brokenLocker struct{}

func (brokenLocker) Acquire(context.Context, string, string, time.Duration) (bool, error) {
	return false, model.ErrUnavailable
}
func (brokenLocker) Release(context.Context, string, string) error { return errors.New("down") }

func TestARunProceedsWhenTheLockerIsDown(t *testing.T) {
	t.Parallel()
	env := newFixture(t, func(deps *schedule.Deps) { deps.Locker = brokenLocker{} })
	env.createOneOff(start, "a@example.org")
	claim := env.claimOne()

	result, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)

	require.NoError(t, err)
	assert.Equal(t, model.RunSent, result.Outcome)
}

func TestARunWithoutALockerStillWorks(t *testing.T) {
	t.Parallel()
	env := newFixture(t, func(deps *schedule.Deps) { deps.Locker = nil })
	env.createOneOff(start, "a@example.org")
	claim := env.claimOne()

	_, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)

	require.NoError(t, err)
}

func TestARenewalExtendsTheLeaseOfTheClaim(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.createOneOff(start, "a@example.org")
	claim := env.claimOne()
	env.clock.Advance(time.Minute)

	until, err := env.svc.Renew(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)

	require.NoError(t, err)
	assert.Equal(t, env.clock.Now().Add(schedule.DefaultLease), until)
	_, err = env.svc.Renew(t.Context(), claim.OrgID, "bad", claim.Epoch)
	require.ErrorIs(t, err, model.ErrInvalid)
}

// countingRenewals counts the lease renewals that reach the store.
type countingRenewals struct {
	ports.ScheduleStore
	renewals atomic.Int32
}

func (c *countingRenewals) RenewScheduleLease(ctx context.Context, orgID model.OrgID, id model.ScheduleID, epoch int64, now time.Time, lease time.Duration) (time.Time, error) {
	c.renewals.Add(1)
	return c.ScheduleStore.RenewScheduleLease(ctx, orgID, id, epoch, now, lease)
}

func TestARunRenewsItsLeaseWhileSendingALongList(t *testing.T) {
	t.Parallel()
	counter := &countingRenewals{}
	env := newFixture(t, func(deps *schedule.Deps) {
		counter.ScheduleStore = deps.Schedules
		deps.Schedules = counter
	})
	addresses := make([]string, 45)
	for i := range addresses {
		addresses[i] = fmt.Sprintf("user%d@example.org", i)
	}
	env.createOneOff(start, addresses...)
	claim := env.claimOne()
	env.sender.failWith = func(int, string) error {
		env.clock.Advance(10 * time.Second) // time passes while sending
		return nil
	}

	result, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)

	require.NoError(t, err)
	assert.Equal(t, len(addresses), result.Sent)
	assert.GreaterOrEqual(t, counter.renewals.Load(), int32(5), "450 seconds of sending with a 120 second lease")
}

func TestExecuteRefusesUnknownOrMalformedSchedules(t *testing.T) {
	t.Parallel()
	env := newFixture(t)

	_, err := env.svc.Execute(t.Context(), orgA, "bad", 1)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = env.svc.Execute(t.Context(), orgA, "sch_01JE5Z3W3Q8V7K2N4M6P8R0T2A", 1)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = env.svc.ClaimDue(t.Context(), 0)
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestClaimsOrderTheOldestDueFirst(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	later := env.createOneOff(start.Add(2*time.Minute), "a@example.org")
	sooner := env.createOneOff(start.Add(time.Minute), "a@example.org")
	env.clock.Advance(time.Hour)

	claims, err := env.svc.ClaimDue(t.Context(), 10)

	require.NoError(t, err)
	ids := []model.ScheduleID{claims[0].ID, claims[1].ID}
	assert.Equal(t, []model.ScheduleID{sooner.ID, later.ID}, ids)
	assert.True(t, sort.SliceIsSorted(claims, func(i, j int) bool { return claims[i].DueAt.Before(claims[j].DueAt) }))
}

func TestExecuteNeedsTheOrganizationOfTheSchedule(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.createOneOff(start, "a@example.org")
	claim := env.claimOne()

	_, err := env.svc.Execute(t.Context(), orgB, string(claim.ID), claim.Epoch)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = env.svc.Renew(t.Context(), orgB, string(claim.ID), claim.Epoch)
	require.ErrorIs(t, err, model.ErrNotFound)
	assert.Zero(t, env.sender.calls)
}
