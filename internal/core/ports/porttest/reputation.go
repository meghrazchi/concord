package porttest

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// ReputationStoreFactory returns two handles on one fresh, empty backend:
// two replicas of the Mail Core sharing it (the memory driver returns the
// same store twice).
type ReputationStoreFactory func(t *testing.T) (a, b ports.ReputationStore)

// RunReputationStoreSuite checks ports.ReputationStore.
func RunReputationStoreSuite(t *testing.T, newStore ReputationStoreFactory) {
	t.Helper()
	orgA := model.NewOrgID(model.UUID{1, 0xa})
	dom := model.NewDomainID(model.UUID{2, 1})
	tx := model.OrgSubject(orgA, model.StreamTransactional)
	now := base.Truncate(time.Hour).Add(30*time.Minute + 15*time.Second)

	t.Run("outcomes sum over minute and hour windows", func(t *testing.T) {
		t.Parallel()
		store, _ := newStore(t)
		ctx := t.Context()
		one := model.OutcomeCounts{Delivered: 10, Bounced: 2, HardBounced: 1, Complained: 1, Deferred: 3}
		require.NoError(t, store.AddOutcomes(ctx, tx, now, one))
		require.NoError(t, store.AddOutcomes(ctx, tx, now.Add(-4*time.Minute), one))
		require.NoError(t, store.AddOutcomes(ctx, tx, now.Add(-6*time.Minute), one))
		require.NoError(t, store.AddOutcomes(ctx, tx, now.Add(-3*time.Hour), one))

		c, err := store.Counts(ctx, tx, now, 5*time.Minute)
		require.NoError(t, err)
		assert.Equal(t, model.OutcomeCounts{Delivered: 20, Bounced: 4, HardBounced: 2, Complained: 2, Deferred: 6}, c,
			"the last five minute buckets")
		c, err = store.Counts(ctx, tx, now, 24*time.Hour)
		require.NoError(t, err)
		assert.Equal(t, int64(40), c.Delivered, "the hour buckets of the last day")
		c, err = store.Counts(ctx, tx, now, 2*time.Hour)
		require.NoError(t, err)
		assert.Equal(t, int64(30), c.Delivered, "the last two hour buckets")

		other, err := store.Counts(ctx, model.OrgSubject(orgA, model.StreamMarketing), now, time.Hour)
		require.NoError(t, err)
		assert.True(t, other.IsZero(), "subjects are independent")
	})

	t.Run("invalid input", func(t *testing.T) {
		t.Parallel()
		store, _ := newStore(t)
		ctx := t.Context()
		bad := model.ReputationSubject{Scope: model.ScopeDomain, OrgID: orgA}
		require.ErrorIs(t, store.AddOutcomes(ctx, bad, now, model.OutcomeCounts{}), model.ErrInvalid)
		require.ErrorIs(t, store.AddOutcomes(ctx, tx, now, model.OutcomeCounts{Delivered: -1}), model.ErrInvalid)
		require.ErrorIs(t, store.AddOutcomes(ctx, tx, time.Time{}, model.OutcomeCounts{}), model.ErrInvalid)
		_, err := store.Counts(ctx, tx, now, 0)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = store.Counts(ctx, tx, now, 9*24*time.Hour)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = store.Counts(ctx, bad, now, time.Hour)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = store.GetBreaker(ctx, bad)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, _, err = store.SwapBreaker(ctx, model.Breaker{Subject: model.PoolSubject("tx"), State: model.BreakerOpen})
		require.ErrorIs(t, err, model.ErrInvalid, "pools have no breaker")
		_, _, err = store.SwapBreaker(ctx, model.Breaker{Subject: tx, State: "melting"})
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = store.DueBreakers(ctx, now, 0)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = store.ListBreakers(ctx, "nope")
		require.ErrorIs(t, err, model.ErrInvalid)
		_, _, err = store.AdmitVolume(ctx, orgA, now, 0, 10)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, _, err = store.AdmitVolume(ctx, "nope", now, 1, 10)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = store.HourlyVolumes(ctx, orgA, now, now.Add(-2*time.Hour))
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = store.HourlyVolumes(ctx, orgA, now.Add(-10*24*time.Hour), now)
		require.ErrorIs(t, err, model.ErrInvalid)
	})

	t.Run("breakers compare and swap, and are shared by replicas", func(t *testing.T) {
		t.Parallel()
		replicaA, replicaB := newStore(t)
		ctx := t.Context()
		sub := model.DomainSubject(orgA, dom, model.StreamMarketing)

		got, err := replicaB.GetBreaker(ctx, sub)
		require.NoError(t, err)
		assert.Equal(t, model.ClosedBreaker(sub), got, "a missing breaker is closed at version 0")

		open := model.Breaker{
			Subject: sub, State: model.BreakerOpen, Cause: model.CauseComplaintRate, Since: now,
			CooldownUntil: now.Add(time.Hour), Trips: 1, LastTripAt: now,
			Probe: model.OutcomeCounts{Delivered: 3, Bounced: 1, HardBounced: 1},
		}
		stored, ok, err := replicaA.SwapBreaker(ctx, open)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, int64(1), stored.Version)

		_, ok, err = replicaB.SwapBreaker(ctx, open)
		require.NoError(t, err)
		assert.False(t, ok, "a stale version loses")

		got, err = replicaB.GetBreaker(ctx, sub)
		require.NoError(t, err)
		sameTime(t, open.CooldownUntil, got.CooldownUntil, "cool-down round-trips")
		sameTime(t, open.Since, got.Since, "since round-trips")
		got.CooldownUntil, got.Since, got.LastTripAt = open.CooldownUntil, open.Since, open.LastTripAt
		want := open
		want.Version = 1
		assert.Equal(t, want, got, "the other replica sees the trip")
	})

	t.Run("exactly one concurrent swap wins", func(t *testing.T) {
		t.Parallel()
		a, b := newStore(t)
		ctx := t.Context()
		var wins atomic.Int32
		var wg sync.WaitGroup
		for i := range 8 {
			s := a
			if i%2 == 1 {
				s = b
			}
			wg.Go(func() {
				_, ok, err := s.SwapBreaker(ctx, model.Breaker{Subject: tx, State: model.BreakerWarning, Since: now})
				if err != nil {
					t.Error(err)
				}
				if ok {
					wins.Add(1)
				}
			})
		}
		wg.Wait()
		assert.Equal(t, int32(1), wins.Load())
	})

	runReputationListingSuite(t, newStore)
}

// runReputationListingSuite covers listing, due breakers and the volume
// admission.
func runReputationListingSuite(t *testing.T, newStore ReputationStoreFactory) {
	t.Helper()
	orgA := model.NewOrgID(model.UUID{1, 0xa})
	orgB := model.NewOrgID(model.UUID{1, 0xb})
	dom := model.NewDomainID(model.UUID{2, 1})
	tx := model.OrgSubject(orgA, model.StreamTransactional)
	now := base.Truncate(time.Hour).Add(30*time.Minute + 15*time.Second)
	t.Run("due breakers and listing", func(t *testing.T) {
		t.Parallel()
		store, _ := newStore(t)
		ctx := t.Context()
		swap := func(b model.Breaker) {
			t.Helper()
			_, ok, err := store.SwapBreaker(ctx, b)
			require.NoError(t, err)
			require.True(t, ok)
		}
		late := model.DomainSubject(orgA, dom, model.StreamTransactional)
		review := model.VolumeSubject(orgA)
		otherOrg := model.OrgSubject(orgB, model.StreamMarketing)
		swap(model.Breaker{Subject: late, State: model.BreakerOpen, CooldownUntil: now.Add(-time.Minute)})
		swap(model.Breaker{Subject: tx, State: model.BreakerOpen, CooldownUntil: now.Add(-time.Hour)})
		swap(model.Breaker{Subject: review, State: model.BreakerOpen, ReviewRequired: true, CooldownUntil: now.Add(-time.Hour)})
		swap(model.Breaker{Subject: otherOrg, State: model.BreakerOpen, CooldownUntil: now.Add(time.Hour)})

		due, err := store.DueBreakers(ctx, now, 10)
		require.NoError(t, err)
		assert.Equal(t, []model.ReputationSubject{tx, late}, due, "earliest first; review and future excluded")
		due, err = store.DueBreakers(ctx, now, 1)
		require.NoError(t, err)
		assert.Equal(t, []model.ReputationSubject{tx}, due)

		// Closing removes it from the due list.
		cur, err := store.GetBreaker(ctx, tx)
		require.NoError(t, err)
		cur.State = model.BreakerHalfOpen
		swap(cur)
		due, err = store.DueBreakers(ctx, now.Add(2*time.Hour), 10)
		require.NoError(t, err)
		assert.Equal(t, []model.ReputationSubject{late, otherOrg}, due)

		list, err := store.ListBreakers(ctx, orgA)
		require.NoError(t, err)
		keys := make([]string, len(list))
		for i := range list {
			keys[i] = list[i].Subject.Key()
		}
		assert.Equal(t, []string{late.Key(), tx.Key(), review.Key()}, keys, "key order, only the organization's")
		list, err = store.ListBreakers(ctx, orgB)
		require.NoError(t, err)
		require.Len(t, list, 1)
		assert.Equal(t, otherOrg, list[0].Subject)
	})

	t.Run("volume is admitted up to the limit, per hour, across replicas", func(t *testing.T) {
		t.Parallel()
		replicaA, replicaB := newStore(t)
		ctx := t.Context()
		ok, total, err := replicaA.AdmitVolume(ctx, orgA, now, 6, 10)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, int64(6), total)
		ok, total, err = replicaB.AdmitVolume(ctx, orgA, now, 5, 10)
		require.NoError(t, err)
		assert.False(t, ok, "the shared hour would exceed the limit")
		assert.Equal(t, int64(6), total, "a refusal adds nothing")
		ok, total, err = replicaB.AdmitVolume(ctx, orgA, now, 5, 0)
		require.NoError(t, err)
		assert.True(t, ok, "no limit")
		assert.Equal(t, int64(11), total)
		ok, _, err = replicaA.AdmitVolume(ctx, orgA, now.Add(-2*time.Hour), 3, 10)
		require.NoError(t, err)
		assert.True(t, ok)
		ok, _, err = replicaA.AdmitVolume(ctx, orgB, now, 7, 10)
		require.NoError(t, err)
		assert.True(t, ok)

		v, err := replicaA.HourlyVolumes(ctx, orgA, now.Add(-3*time.Hour), now.Add(time.Hour))
		require.NoError(t, err)
		assert.Equal(t, []int64{0, 3, 0, 11}, v)
		v, err = replicaA.HourlyVolumes(ctx, orgA, now, now)
		require.NoError(t, err)
		assert.Empty(t, v)
	})

	t.Run("concurrent admissions never pass the limit", func(t *testing.T) {
		t.Parallel()
		a, b := newStore(t)
		ctx := t.Context()
		var admitted atomic.Int64
		var wg sync.WaitGroup
		for i := range 20 {
			s := a
			if i%2 == 1 {
				s = b
			}
			wg.Go(func() {
				ok, _, err := s.AdmitVolume(ctx, orgA, now, 3, 30)
				if err != nil {
					t.Error(err)
				}
				if ok {
					admitted.Add(3)
				}
			})
		}
		wg.Wait()
		assert.Equal(t, int64(30), admitted.Load())
	})
}
