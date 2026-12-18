package schedule_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/schedule"
)

func TestPauseAndResumeAreIdempotent(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created := env.createOneOff(start.Add(time.Hour), "a@example.org")

	for range 2 {
		paused, err := env.svc.Pause(t.Context(), ownerA(), string(created.ID))
		require.NoError(t, err)
		assert.Equal(t, model.SchedulePaused, paused.Status)
	}
	for range 2 {
		resumed, err := env.svc.Resume(t.Context(), ownerA(), string(created.ID))
		require.NoError(t, err)
		assert.Equal(t, model.ScheduleActive, resumed.Status)
		assert.Equal(t, created.NextRunAt, resumed.NextRunAt)
	}
}

func TestAPausedScheduleIsNotClaimed(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created := env.createOneOff(start, "a@example.org")
	_, err := env.svc.Pause(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)

	claims, err := env.svc.ClaimDue(t.Context(), 10)

	require.NoError(t, err)
	assert.Empty(t, claims)
}

func TestCancelEndsAScheduleForGood(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created := env.createOneOff(start.Add(time.Hour), "a@example.org")

	canceled, err := env.svc.Cancel(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)
	again, err := env.svc.Cancel(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)

	assert.Equal(t, model.ScheduleCanceled, canceled.Status)
	assert.Equal(t, model.ScheduleCanceled, again.Status)
	_, err = env.svc.Pause(t.Context(), ownerA(), string(created.ID))
	require.ErrorIs(t, err, model.ErrScheduleState)
	_, err = env.svc.Resume(t.Context(), ownerA(), string(created.ID))
	require.ErrorIs(t, err, model.ErrScheduleState)
}

func TestCancelingARunningScheduleFencesOutItsRun(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created := env.createOneOff(start, "a@example.org")
	claim := env.claimOne()

	_, err := env.svc.Cancel(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)

	_, err = env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)
	require.ErrorIs(t, err, model.ErrLeaseStale)
	assert.Zero(t, env.sender.calls)
}

func TestCompletedSchedulesCannotBePausedOrCanceled(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created := env.createOneOff(start, "a@example.org")
	claim := env.claimOne()
	_, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)
	require.NoError(t, err)

	_, err = env.svc.Pause(t.Context(), ownerA(), string(created.ID))
	require.ErrorIs(t, err, model.ErrScheduleState)
	_, err = env.svc.Cancel(t.Context(), ownerA(), string(created.ID))
	require.ErrorIs(t, err, model.ErrScheduleState)
}

func TestResumeRefusesAMomentThatPassedLongAgo(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created := env.createOneOff(start.Add(time.Hour), "a@example.org")
	_, err := env.svc.Pause(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)

	env.clock.Advance(time.Hour + schedule.ResumeGrace + time.Minute)
	_, err = env.svc.Resume(t.Context(), ownerA(), string(created.ID))

	require.ErrorIs(t, err, model.ErrScheduleState)
}

func TestResumeOfARecentlyMissedMomentRunsAtOnce(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created := env.createOneOff(start.Add(time.Hour), "a@example.org")
	_, err := env.svc.Pause(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)

	env.clock.Advance(time.Hour + 10*time.Minute)
	_, err = env.svc.Resume(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)

	claims, err := env.svc.ClaimDue(t.Context(), 10)
	require.NoError(t, err)
	assert.Len(t, claims, 1)
}

func TestResumeOfACronScheduleContinuesAfterNow(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created, err := env.svc.Create(t.Context(), ownerA(), schedule.CreateInput{
		DomainID: string(domainA), Kind: model.ScheduleCron, CronExpr: "0 9 * * *", Payload: payloadTo("a@example.org"),
	})
	require.NoError(t, err)
	_, err = env.svc.Pause(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)

	env.clock.Set(time.Date(2027, 1, 10, 10, 0, 0, 0, time.UTC))
	resumed, err := env.svc.Resume(t.Context(), ownerA(), string(created.ID))

	require.NoError(t, err)
	assert.Equal(t, time.Date(2027, 1, 11, 9, 0, 0, 0, time.UTC), resumed.NextRunAt)
}

func TestResumeOfARecipientTimeZoneScheduleKeepsTheEarliestPendingSlot(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	payload := payloadTo("kiri@example.org", "la@example.org")
	payload.Recipients[0].Timezone = "Pacific/Kiritimati"
	payload.Recipients[1].Timezone = "America/Los_Angeles"
	created, err := env.svc.Create(t.Context(), ownerA(), schedule.CreateInput{
		DomainID: string(domainA), Kind: model.ScheduleRecipientTZ, LocalRunAt: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), Payload: payload,
	})
	require.NoError(t, err)
	_, err = env.svc.Pause(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)

	resumed, err := env.svc.Resume(t.Context(), ownerA(), string(created.ID))

	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 12, 19, 19, 0, 0, 0, time.UTC), resumed.NextRunAt)
}

func TestLifecycleChecksTheCaller(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created := env.createOneOff(start.Add(time.Hour), "a@example.org")
	readOnly := principalOf(orgA, model.ScopeSendRead)

	for name, call := range map[string]func(model.Principal, string) (model.Schedule, error){
		"pause":  func(p model.Principal, id string) (model.Schedule, error) { return env.svc.Pause(t.Context(), p, id) },
		"resume": func(p model.Principal, id string) (model.Schedule, error) { return env.svc.Resume(t.Context(), p, id) },
		"cancel": func(p model.Principal, id string) (model.Schedule, error) { return env.svc.Cancel(t.Context(), p, id) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := call(readOnly, string(created.ID))
			require.ErrorIs(t, err, model.ErrPermissionDenied)
			_, err = call(principalOf(orgB), string(created.ID))
			require.ErrorIs(t, err, model.ErrNotFound)
			_, err = call(ownerA(), "bad")
			require.ErrorIs(t, err, model.ErrInvalid)
		})
	}
}
