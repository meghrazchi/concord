package porttest

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

const scheduleLease = time.Minute

func newScheduleOf(t *testing.T, dom model.Domain, kind model.ScheduleKind, dueN int) (model.Schedule, []model.ScheduleSlot) {
	t.Helper()
	sched := model.Schedule{
		ID: model.NewScheduleID(newUUID(t)), OrgID: dom.OrgID, DomainID: dom.ID, Kind: kind, Timezone: "Europe/Berlin",
		NextRunAt: at(dueN), Status: model.ScheduleActive, CreatedAt: at(dueN), UpdatedAt: at(dueN),
		Payload: model.SchedulePayload{
			From: "hello@" + dom.Name, Recipients: []model.ScheduleRecipient{{Email: "ana@example.com", Timezone: "Asia/Tokyo"}, {Email: "bo@example.com"}},
			Subject: "Hi", Text: "Body", Tags: []string{"nightly"}, Variables: map[string]any{"name": "Ana"},
		},
	}
	var slots []model.ScheduleSlot
	switch kind {
	case model.ScheduleCron:
		sched.CronExpr = "0 9 * * 1"
	case model.ScheduleRecipientTZ:
		sched.LocalRunAt = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
		slots = []model.ScheduleSlot{{Timezone: "Asia/Tokyo", DueAt: at(dueN)}, {Timezone: "Europe/Berlin", DueAt: at(dueN + 3600)}}
	case model.ScheduleOneOff:
	}
	return sched, slots
}

func storedSchedule(t *testing.T, stores ports.Stores, dom model.Domain, kind model.ScheduleKind, dueN int) model.Schedule {
	t.Helper()
	sched, slots := newScheduleOf(t, dom, kind, dueN)
	require.NoError(t, stores.Schedules.CreateSchedule(t.Context(), dom.OrgID, sched, slots))
	return sched
}

func scheduleIDs(claims []model.ScheduleClaim) []model.ScheduleID {
	out := make([]model.ScheduleID, len(claims))
	for i := range claims {
		out[i] = claims[i].ID
	}
	return out
}

func finish(epoch int64, n int) model.ScheduleRunCompletion {
	return model.ScheduleRunCompletion{
		Epoch: epoch, At: at(n), Outcome: model.RunSent, Status: model.ScheduleActive, NextRunAt: at(n + 86400),
	}
}

// RunScheduleStoreSuite runs the ports.ScheduleStore contract.
func RunScheduleStoreSuite(t *testing.T, newDriver TxFactory) {
	t.Helper()
	for name, run := range map[string]func(*testing.T, TxFactory){
		"CreateGetList":        scheduleCreateGetList,
		"CreateRules":          scheduleCreateRules,
		"TenantIsolation":      scheduleTenantIsolation,
		"StatusChanges":        scheduleStatusChanges,
		"Claim":                scheduleClaim,
		"ClaimInTenantTx":      scheduleClaimInTenantTx,
		"FencingRenewAndSlots": scheduleFencing,
		"CompleteRun":          scheduleCompleteRun,
		"StalledScheduler":     scheduleStalledScheduler,
		"RacingClaims":         scheduleRacingClaims,
		"DomainDeleteCascades": scheduleDomainDelete,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			run(t, newDriver)
		})
	}
}

func scheduleCreateGetList(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, stores)
	dom := storedDomain(ctx, t, stores, org.ID, 1, model.DomainActive)

	oneOff := storedSchedule(t, stores, dom, model.ScheduleOneOff, 10)
	cron := storedSchedule(t, stores, dom, model.ScheduleCron, 20)
	zoned := storedSchedule(t, stores, dom, model.ScheduleRecipientTZ, 30)

	got, err := stores.Schedules.GetSchedule(ctx, org.ID, cron.ID)
	require.NoError(t, err)
	assert.Equal(t, cron.CronExpr, got.CronExpr)
	assert.Equal(t, model.ScheduleCron, got.Kind)
	assert.Equal(t, model.ScheduleActive, got.Status)
	assert.Equal(t, "Europe/Berlin", got.Timezone)
	assert.Equal(t, dom.ID, got.DomainID)
	assert.Equal(t, cron.Payload, got.Payload, "the payload round-trips")
	assert.Zero(t, got.LeaseEpoch)
	assert.True(t, got.LastRunAt.IsZero())
	sameTime(t, at(20), got.NextRunAt)
	sameTime(t, at(20), got.CreatedAt)

	zonedGot, err := stores.Schedules.GetSchedule(ctx, org.ID, zoned.ID)
	require.NoError(t, err)
	assert.Equal(t, 2026, zonedGot.LocalRunAt.Year(), "the local date and time survive")
	assert.Equal(t, 9, zonedGot.LocalRunAt.Hour())

	slots, err := stores.Schedules.ListScheduleSlots(ctx, org.ID, zoned.ID)
	require.NoError(t, err)
	require.Len(t, slots, 2)
	assert.Equal(t, "Asia/Tokyo", slots[0].Timezone, "slots are ordered by due time")
	assert.True(t, slots[0].Pending())
	sameTime(t, at(30), slots[0].DueAt)
	noSlots, err := stores.Schedules.ListScheduleSlots(ctx, org.ID, oneOff.ID)
	require.NoError(t, err)
	assert.Empty(t, noSlots)

	all := collect(t, 2, func(page model.PageRequest) (model.Page[model.Schedule], error) {
		return stores.Schedules.ListSchedules(ctx, org.ID, page)
	})
	require.Len(t, all, 3)
	assert.Equal(t, []model.ScheduleID{zoned.ID, cron.ID, oneOff.ID}, []model.ScheduleID{all[0].ID, all[1].ID, all[2].ID}, "newest first")

	_, err = stores.Schedules.GetSchedule(ctx, org.ID, model.NewScheduleID(newUUID(t)))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Schedules.ListSchedules(ctx, org.ID, model.PageRequest{Cursor: "%%%"})
	require.ErrorIs(t, err, model.ErrInvalid, "a malformed cursor")
}

func scheduleCreateRules(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org, other := newOrg(t, stores), newOrg(t, stores)
	dom := storedDomain(ctx, t, stores, org.ID, 1, model.DomainActive)
	foreign := storedDomain(ctx, t, stores, other.ID, 1, model.DomainActive)

	sched, _ := newScheduleOf(t, dom, model.ScheduleOneOff, 10)
	require.NoError(t, stores.Schedules.CreateSchedule(ctx, org.ID, sched, nil))
	require.ErrorIs(t, stores.Schedules.CreateSchedule(ctx, org.ID, sched, nil), model.ErrConflict, "the same ID twice")

	fresh, _ := newScheduleOf(t, dom, model.ScheduleOneOff, 10)
	fresh.DomainID = foreign.ID
	require.ErrorIs(t, stores.Schedules.CreateSchedule(ctx, org.ID, fresh, nil), model.ErrNotFound, "another organization'sched domain")
	fresh.DomainID = model.NewDomainID(newUUID(t))
	require.ErrorIs(t, stores.Schedules.CreateSchedule(ctx, org.ID, fresh, nil), model.ErrNotFound, "an unknown domain")
	fresh.DomainID = dom.ID
	require.ErrorIs(t, stores.Schedules.CreateSchedule(ctx, missingOrg(t), fresh, nil), model.ErrInvalid, "the schedule names another tenant")

	cases := map[string]func(*model.Schedule, *[]model.ScheduleSlot){
		"an unknown kind": func(sched *model.Schedule, _ *[]model.ScheduleSlot) { sched.Kind = "weekly" },
		"a cron schedule without orgA cron": func(sched *model.Schedule, _ *[]model.ScheduleSlot) {
			sched.Kind, sched.CronExpr = model.ScheduleCron, ""
		},
		"a cron expression on orgA one-off": func(sched *model.Schedule, _ *[]model.ScheduleSlot) { sched.CronExpr = "* * * * *" },
		"no timezone":                       func(sched *model.Schedule, _ *[]model.ScheduleSlot) { sched.Timezone = "" },
		"no first run":                      func(sched *model.Schedule, _ *[]model.ScheduleSlot) { sched.NextRunAt = time.Time{} },
		"a status other than active":        func(sched *model.Schedule, _ *[]model.ScheduleSlot) { sched.Status = model.SchedulePaused },
		"a lease epoch":                     func(sched *model.Schedule, _ *[]model.ScheduleSlot) { sched.LeaseEpoch = 3 },
		"slots on orgA one-off": func(_ *model.Schedule, slots *[]model.ScheduleSlot) {
			*slots = []model.ScheduleSlot{{Timezone: "UTC", DueAt: at(1)}}
		},
		"a recipient_tz without slots": func(sched *model.Schedule, _ *[]model.ScheduleSlot) {
			sched.Kind, sched.LocalRunAt = model.ScheduleRecipientTZ, at(1)
		},
		"a local time on orgA one-off":    func(sched *model.Schedule, _ *[]model.ScheduleSlot) { sched.LocalRunAt = at(1) },
		"an empty ID":                     func(sched *model.Schedule, _ *[]model.ScheduleSlot) { sched.ID = "" },
		"a creation time that is missing": func(sched *model.Schedule, _ *[]model.ScheduleSlot) { sched.CreatedAt = time.Time{} },
		"an update time that is missing":  func(sched *model.Schedule, _ *[]model.ScheduleSlot) { sched.UpdatedAt = time.Time{} },
		"a missing domain":                func(sched *model.Schedule, _ *[]model.ScheduleSlot) { sched.DomainID = "" },
	}
	for name, mutate := range cases {
		bad, slots := newScheduleOf(t, dom, model.ScheduleOneOff, 10)
		mutate(&bad, &slots)
		require.ErrorIs(t, stores.Schedules.CreateSchedule(ctx, org.ID, bad, slots), model.ErrInvalid, name)
	}

	dupSlots, slots := newScheduleOf(t, dom, model.ScheduleRecipientTZ, 10)
	slots = append(slots, slots[0])
	require.ErrorIs(t, stores.Schedules.CreateSchedule(ctx, org.ID, dupSlots, slots), model.ErrInvalid, "two slots of one zone")

	limited := newOrg(t, stores)
	ld := storedDomain(ctx, t, stores, limited.ID, 1, model.DomainActive)
	for range ports.MaxSchedulesPerOrganization {
		storedSchedule(t, stores, ld, model.ScheduleOneOff, 10)
	}
	over, _ := newScheduleOf(t, ld, model.ScheduleOneOff, 10)
	require.ErrorIs(t, stores.Schedules.CreateSchedule(ctx, limited.ID, over, nil), model.ErrInvalid, "the organization limit")
	page, err := stores.Schedules.ListSchedules(ctx, limited.ID, model.PageRequest{Size: 1})
	require.NoError(t, err)
	_, err = stores.Schedules.CancelSchedule(ctx, limited.ID, page.Items[0].ID, at(50))
	require.NoError(t, err)
	require.NoError(t, stores.Schedules.CreateSchedule(ctx, limited.ID, over, nil), "a canceled schedule no longer counts")
}

func scheduleTenantIsolation(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	da := storedDomain(ctx, t, stores, orgA.ID, 1, model.DomainActive)
	mine := storedSchedule(t, stores, da, model.ScheduleRecipientTZ, 10)

	_, err := stores.Schedules.GetSchedule(ctx, orgB.ID, mine.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Schedules.ListScheduleSlots(ctx, orgB.ID, mine.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Schedules.PauseSchedule(ctx, orgB.ID, mine.ID, at(20))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Schedules.CancelSchedule(ctx, orgB.ID, mine.ID, at(20))
	require.ErrorIs(t, err, model.ErrNotFound)
	page, err := stores.Schedules.ListSchedules(ctx, orgB.ID, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)

	claims, err := stores.Schedules.ClaimDueSchedules(ctx, at(100), scheduleLease, 10)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	require.Equal(t, orgA.ID, claims[0].OrgID)
	err = stores.Schedules.CompleteScheduleRun(ctx, orgB.ID, mine.ID, finish(claims[0].Epoch, 101))
	require.ErrorIs(t, err, model.ErrNotFound, "another organization cannot complete the run")
	_, err = stores.Schedules.RenewScheduleLease(ctx, orgB.ID, mine.ID, claims[0].Epoch, at(101), scheduleLease)
	require.ErrorIs(t, err, model.ErrNotFound)
	err = stores.Schedules.CompleteScheduleSlot(ctx, orgB.ID, mine.ID, claims[0].Epoch, "Asia/Tokyo", at(101))
	require.ErrorIs(t, err, model.ErrNotFound)
}

func scheduleStatusChanges(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, stores)
	dom := storedDomain(ctx, t, stores, org.ID, 1, model.DomainActive)

	sched := storedSchedule(t, stores, dom, model.ScheduleCron, 10)
	paused, err := stores.Schedules.PauseSchedule(ctx, org.ID, sched.ID, at(20))
	require.NoError(t, err)
	assert.Equal(t, model.SchedulePaused, paused.Status)
	sameTime(t, at(20), paused.UpdatedAt)
	_, err = stores.Schedules.PauseSchedule(ctx, org.ID, sched.ID, at(21))
	require.ErrorIs(t, err, model.ErrScheduleState, "pausing orgA paused schedule")

	claims, err := stores.Schedules.ClaimDueSchedules(ctx, at(1000), scheduleLease, 10)
	require.NoError(t, err)
	assert.Empty(t, claims, "a paused schedule is never claimed")

	resumed, err := stores.Schedules.ResumeSchedule(ctx, org.ID, sched.ID, at(500), at(30))
	require.NoError(t, err)
	assert.Equal(t, model.ScheduleActive, resumed.Status)
	sameTime(t, at(500), resumed.NextRunAt)
	_, err = stores.Schedules.ResumeSchedule(ctx, org.ID, sched.ID, at(500), at(31))
	require.ErrorIs(t, err, model.ErrScheduleState, "resuming an active schedule")
	_, err = stores.Schedules.ResumeSchedule(ctx, org.ID, sched.ID, time.Time{}, at(31))
	require.ErrorIs(t, err, model.ErrInvalid, "resuming without orgA next run")

	canceled, err := stores.Schedules.CancelSchedule(ctx, org.ID, sched.ID, at(40))
	require.NoError(t, err)
	assert.Equal(t, model.ScheduleCanceled, canceled.Status)
	_, err = stores.Schedules.PauseSchedule(ctx, org.ID, sched.ID, at(41))
	require.ErrorIs(t, err, model.ErrScheduleState, "pausing a canceled schedule")
	_, err = stores.Schedules.ResumeSchedule(ctx, org.ID, sched.ID, at(500), at(41))
	require.ErrorIs(t, err, model.ErrScheduleState, "resuming a canceled schedule")
	_, err = stores.Schedules.CancelSchedule(ctx, org.ID, sched.ID, at(41))
	require.ErrorIs(t, err, model.ErrScheduleState, "canceling a canceled schedule")

	missing := model.NewScheduleID(newUUID(t))
	_, err = stores.Schedules.PauseSchedule(ctx, org.ID, missing, at(41))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Schedules.PauseSchedule(ctx, org.ID, sched.ID, time.Time{})
	require.ErrorIs(t, err, model.ErrInvalid, "a zero time")
}

func scheduleClaim(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	da, db := storedDomain(ctx, t, stores, orgA.ID, 1, model.DomainActive), storedDomain(ctx, t, stores, orgB.ID, 1, model.DomainActive)
	late := storedSchedule(t, stores, da, model.ScheduleOneOff, 30)
	early := storedSchedule(t, stores, db, model.ScheduleCron, 20)
	future := storedSchedule(t, stores, da, model.ScheduleOneOff, 5000)
	paused := storedSchedule(t, stores, db, model.ScheduleOneOff, 10)
	_, err := stores.Schedules.PauseSchedule(ctx, orgB.ID, paused.ID, at(11))
	require.NoError(t, err)

	claims, err := stores.Schedules.ClaimDueSchedules(ctx, at(100), scheduleLease, 1)
	require.NoError(t, err)
	require.Equal(t, []model.ScheduleID{early.ID}, scheduleIDs(claims), "the oldest due schedule comes first and limit applies")
	assert.Equal(t, int64(1), claims[0].Epoch)
	assert.Equal(t, 1, claims[0].Attempts)
	assert.Equal(t, model.ScheduleCron, claims[0].Kind)
	assert.Equal(t, orgB.ID, claims[0].OrgID)
	sameTime(t, at(20), claims[0].DueAt)
	sameTime(t, at(100).Add(scheduleLease), claims[0].LeaseUntil)

	stored, err := stores.Schedules.GetSchedule(ctx, orgB.ID, early.ID)
	require.NoError(t, err)
	assert.Equal(t, model.ScheduleRunning, stored.Status)
	assert.Equal(t, int64(1), stored.LeaseEpoch)
	sameTime(t, claims[0].LeaseUntil, stored.LeaseUntil)

	claims, err = stores.Schedules.ClaimDueSchedules(ctx, at(100), scheduleLease, 10)
	require.NoError(t, err)
	assert.Equal(t, []model.ScheduleID{late.ID}, scheduleIDs(claims), "a leased schedule is not claimed again; future and paused ones are not due")

	claims, err = stores.Schedules.ClaimDueSchedules(ctx, at(100).Add(scheduleLease-time.Second), scheduleLease, 10)
	require.NoError(t, err)
	assert.Empty(t, claims, "one second before the lease ends")

	claims, err = stores.Schedules.ClaimDueSchedules(ctx, at(100).Add(scheduleLease), scheduleLease, 10)
	require.NoError(t, err)
	assert.ElementsMatch(t, []model.ScheduleID{early.ID, late.ID}, scheduleIDs(claims), "an expired lease is taken over")
	for _, claim := range claims {
		assert.Equal(t, int64(2), claim.Epoch, "the takeover raises the fencing token")
		assert.Equal(t, 2, claim.Attempts)
	}

	claims, err = stores.Schedules.ClaimDueSchedules(ctx, at(5000), scheduleLease, 10)
	require.NoError(t, err)
	assert.ElementsMatch(t, []model.ScheduleID{future.ID, early.ID, late.ID}, scheduleIDs(claims), "a schedule becomes due at its time (the two claims nobody finished are taken over)")

	for _, bad := range []struct {
		name  string
		now   time.Time
		lease time.Duration
		limit int
	}{{"zero time", time.Time{}, scheduleLease, 1}, {"no lease", at(1), 0, 1}, {"no limit", at(1), scheduleLease, 0}, {"negative limit", at(1), scheduleLease, -1}} {
		_, err = stores.Schedules.ClaimDueSchedules(ctx, bad.now, bad.lease, bad.limit)
		require.ErrorIs(t, err, model.ErrInvalid, bad.name)
	}
}

func scheduleClaimInTenantTx(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, tx := newDriver(t)
	ctx := t.Context()
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	da, db := storedDomain(ctx, t, stores, orgA.ID, 1, model.DomainActive), storedDomain(ctx, t, stores, orgB.ID, 1, model.DomainActive)
	mine := storedSchedule(t, stores, da, model.ScheduleOneOff, 10)
	storedSchedule(t, stores, db, model.ScheduleOneOff, 10)

	var claimed []model.ScheduleClaim
	err := tx.InTenantTx(ctx, orgA.ID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		claimed, err = tx.Schedules.ClaimDueSchedules(ctx, at(100), scheduleLease, 10)
		if err != nil {
			return fmt.Errorf("claim: %w", err)
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []model.ScheduleID{mine.ID}, scheduleIDs(claimed), "inside orgA tenant transaction only that tenant'sched schedules are claimed")
}

func scheduleFencing(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, stores)
	dom := storedDomain(ctx, t, stores, org.ID, 1, model.DomainActive)
	sched := storedSchedule(t, stores, dom, model.ScheduleRecipientTZ, 10)
	first := mustClaimOne(t, stores, at(100))

	renewedUntil, err := stores.Schedules.RenewScheduleLease(ctx, org.ID, sched.ID, first.Epoch, at(130), scheduleLease)
	require.NoError(t, err)
	sameTime(t, at(130).Add(scheduleLease), renewedUntil)
	_, err = stores.Schedules.RenewScheduleLease(ctx, org.ID, sched.ID, first.Epoch+1, at(130), scheduleLease)
	require.ErrorIs(t, err, model.ErrLeaseStale, "an epoch that was never issued")
	_, err = stores.Schedules.RenewScheduleLease(ctx, org.ID, sched.ID, 0, at(130), scheduleLease)
	require.ErrorIs(t, err, model.ErrLeaseStale, "no epoch")
	_, err = stores.Schedules.RenewScheduleLease(ctx, org.ID, sched.ID, first.Epoch, at(130), 0)
	require.ErrorIs(t, err, model.ErrInvalid, "no lease")

	require.NoError(t, stores.Schedules.CompleteScheduleSlot(ctx, org.ID, sched.ID, first.Epoch, "Asia/Tokyo", at(140)))
	require.NoError(t, stores.Schedules.CompleteScheduleSlot(ctx, org.ID, sched.ID, first.Epoch, "Asia/Tokyo", at(150)), "completing orgA slot twice changes nothing")
	slots, err := stores.Schedules.ListScheduleSlots(ctx, org.ID, sched.ID)
	require.NoError(t, err)
	assert.False(t, slots[0].Pending())
	sameTime(t, at(140), slots[0].CompletedAt)
	assert.Equal(t, first.Epoch, slots[0].CompletedEpoch)
	assert.True(t, slots[1].Pending())
	require.ErrorIs(t, stores.Schedules.CompleteScheduleSlot(ctx, org.ID, sched.ID, first.Epoch, "Pacific/Auckland", at(150)), model.ErrNotFound, "a zone with no slot")

	// A second scheduler takes the schedule over once the lease ended.
	second := mustClaimOne(t, stores, at(130).Add(scheduleLease))
	require.Equal(t, first.Epoch+1, second.Epoch)
	_, err = stores.Schedules.RenewScheduleLease(ctx, org.ID, sched.ID, first.Epoch, at(300), scheduleLease)
	require.ErrorIs(t, err, model.ErrLeaseStale, "the first scheduler is fenced out")
	require.ErrorIs(t, stores.Schedules.CompleteScheduleSlot(ctx, org.ID, sched.ID, first.Epoch, "Europe/Berlin", at(300)), model.ErrLeaseStale)
	slots, err = stores.Schedules.ListScheduleSlots(ctx, org.ID, sched.ID)
	require.NoError(t, err)
	assert.True(t, slots[1].Pending(), "a stale slot completion changes nothing")
	require.NoError(t, stores.Schedules.CompleteScheduleSlot(ctx, org.ID, sched.ID, second.Epoch, "Europe/Berlin", at(310)))

	paused, err := stores.Schedules.PauseSchedule(ctx, org.ID, sched.ID, at(320))
	require.NoError(t, err)
	assert.Equal(t, second.Epoch+1, paused.LeaseEpoch, "pausing orgA running schedule raises the fencing token")
	require.ErrorIs(t, stores.Schedules.CompleteScheduleRun(ctx, org.ID, sched.ID, finish(second.Epoch, 330)), model.ErrLeaseStale, "a paused schedule cannot be completed by its old run")
}

func mustClaimOne(t *testing.T, stores ports.Stores, now time.Time) model.ScheduleClaim {
	t.Helper()
	claims, err := stores.Schedules.ClaimDueSchedules(t.Context(), now, scheduleLease, 1)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	return claims[0]
}

func scheduleCompleteRun(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, stores)
	dom := storedDomain(ctx, t, stores, org.ID, 1, model.DomainActive)
	sched := storedSchedule(t, stores, dom, model.ScheduleCron, 10)
	claim := mustClaimOne(t, stores, at(100))

	done := finish(claim.Epoch, 120)
	done.Outcome, done.Reason = model.RunPartial, "SUPPRESSED"
	require.NoError(t, stores.Schedules.CompleteScheduleRun(ctx, org.ID, sched.ID, done))

	got, err := stores.Schedules.GetSchedule(ctx, org.ID, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, model.ScheduleActive, got.Status)
	assert.Equal(t, int64(1), got.RunCount)
	assert.Equal(t, model.RunPartial, got.LastRunOutcome)
	assert.Equal(t, "SUPPRESSED", got.LastRunReason)
	assert.Equal(t, claim.Epoch, got.CompletedEpoch)
	assert.Equal(t, claim.Epoch, got.LeaseEpoch, "completing does not raise the token")
	assert.Zero(t, got.RunAttempts)
	assert.True(t, got.LeaseUntil.IsZero())
	sameTime(t, at(120), got.LastRunAt)
	sameTime(t, at(120+86400), got.NextRunAt)

	require.NoError(t, stores.Schedules.CompleteScheduleRun(ctx, org.ID, sched.ID, done), "a retry after orgA lost answer succeeds")
	again, err := stores.Schedules.GetSchedule(ctx, org.ID, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), again.RunCount, "and counts the run once")

	claims, err := stores.Schedules.ClaimDueSchedules(ctx, at(120+86399), scheduleLease, 1)
	require.NoError(t, err)
	assert.Empty(t, claims, "the next run is not due yet")
	next := mustClaimOne(t, stores, at(120+86400))
	assert.Equal(t, claim.Epoch+1, next.Epoch)
	assert.Equal(t, 1, next.Attempts, "a finished run resets the attempts")

	finished := finish(next.Epoch, 120+86401)
	finished.Status = model.ScheduleCompleted
	require.NoError(t, stores.Schedules.CompleteScheduleRun(ctx, org.ID, sched.ID, finished))
	final, err := stores.Schedules.GetSchedule(ctx, org.ID, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, model.ScheduleCompleted, final.Status)
	claims, err = stores.Schedules.ClaimDueSchedules(ctx, at(10_000_000), scheduleLease, 10)
	require.NoError(t, err)
	assert.Empty(t, claims, "a completed schedule is never claimed")

	invalid := map[string]func(*model.ScheduleRunCompletion){
		"no epoch":               func(c *model.ScheduleRunCompletion) { c.Epoch = 0 },
		"no time":                func(c *model.ScheduleRunCompletion) { c.At = time.Time{} },
		"no next run":            func(c *model.ScheduleRunCompletion) { c.NextRunAt = time.Time{} },
		"an unknown outcome":     func(c *model.ScheduleRunCompletion) { c.Outcome = "lost" },
		"a status of orgA pause": func(c *model.ScheduleRunCompletion) { c.Status = model.SchedulePaused },
		"a reason that is text":  func(c *model.ScheduleRunCompletion) { c.Reason = string(make([]byte, 65)) },
	}
	for name, mutate := range invalid {
		bad := finish(next.Epoch, 120+86402)
		mutate(&bad)
		require.ErrorIs(t, stores.Schedules.CompleteScheduleRun(ctx, org.ID, sched.ID, bad), model.ErrInvalid, name)
	}
	require.ErrorIs(t, stores.Schedules.CompleteScheduleRun(ctx, org.ID, model.NewScheduleID(newUUID(t)), finish(1, 5)), model.ErrNotFound)
}

// scheduleStalledScheduler is the split-brain case of ARCHITECTURE.md
// section 4.5: orgA scheduler stalls past its lease, another takes the schedule
// over, and the first one wakes up and tries to finish its run.
func scheduleStalledScheduler(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, stores)
	dom := storedDomain(ctx, t, stores, org.ID, 1, model.DomainActive)
	sched := storedSchedule(t, stores, dom, model.ScheduleOneOff, 10)

	stalled := mustClaimOne(t, stores, at(100))
	healthy := mustClaimOne(t, stores, at(100).Add(scheduleLease))
	require.Greater(t, healthy.Epoch, stalled.Epoch)

	require.NoError(t, stores.Schedules.CompleteScheduleRun(ctx, org.ID, sched.ID, completedWith(healthy.Epoch, 200)))
	late := completedWith(stalled.Epoch, 300)
	late.Outcome = model.RunFailed
	require.ErrorIs(t, stores.Schedules.CompleteScheduleRun(ctx, org.ID, sched.ID, late), model.ErrLeaseStale, "the stalled scheduler wakes up too late")

	got, err := stores.Schedules.GetSchedule(ctx, org.ID, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, model.ScheduleCompleted, got.Status)
	assert.Equal(t, model.RunSent, got.LastRunOutcome, "the stale completion changed nothing")
	assert.Equal(t, int64(1), got.RunCount)
}

func completedWith(epoch int64, n int) model.ScheduleRunCompletion {
	done := finish(epoch, n)
	done.Status = model.ScheduleCompleted
	return done
}

// scheduleRacingClaims races schedulers for one schedule: exactly one wins.
func scheduleRacingClaims(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, stores)
	dom := storedDomain(ctx, t, stores, org.ID, 1, model.DomainActive)
	storedSchedule(t, stores, dom, model.ScheduleOneOff, 10)

	const schedulers = 8
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range schedulers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			claims, err := stores.Schedules.ClaimDueSchedules(ctx, at(100), scheduleLease, 10)
			assert.NoError(t, err)
			winners.Add(int32(min(len(claims), 1<<20)))
		}()
	}
	wg.Wait()

	assert.Equal(t, int32(1), winners.Load(), "one schedule is leased to exactly one scheduler")
}

func scheduleDomainDelete(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, stores)
	dom := storedDomain(ctx, t, stores, org.ID, 1, model.DomainActive)
	kept := storedDomain(ctx, t, stores, org.ID, 2, model.DomainActive)
	gone := storedSchedule(t, stores, dom, model.ScheduleRecipientTZ, 10)
	stays := storedSchedule(t, stores, kept, model.ScheduleOneOff, 10)

	require.NoError(t, stores.Domains.DeleteDomain(ctx, org.ID, dom.ID))

	_, err := stores.Schedules.GetSchedule(ctx, org.ID, gone.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "deleting orgA domain deletes its schedules")
	_, err = stores.Schedules.GetSchedule(ctx, org.ID, stays.ID)
	require.NoError(t, err)
}
