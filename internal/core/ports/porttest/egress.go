package porttest

import (
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// EgressFactory returns a fresh, empty egress inventory.
type EgressFactory func(t *testing.T) ports.EgressStore

// RunEgressStoreSuite checks ports.EgressStore.
func RunEgressStoreSuite(t *testing.T, newStore EgressFactory) {
	t.Helper()
	day := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	ip := func(t *testing.T, addr, pool, host string) model.EgressIP {
		t.Helper()
		return model.EgressIP{
			ID: newUUID(t), IP: netip.MustParseAddr(addr), Pool: pool, Hostname: host, Status: model.EgressWarming,
			WarmupStartedAt: at(0), StageDay: day, UpdatedAt: at(0),
		}
	}

	t.Run("put, update and list", func(t *testing.T) {
		t.Parallel()
		store := newStore(t)
		ctx := t.Context()
		mta2IP := ip(t, "203.0.113.20", model.PoolTx, "mta2.concord.test")
		mta1IP := ip(t, "203.0.113.10", model.PoolTx, "mta1.concord.test")
		mta3IP := ip(t, "2001:db8::1", model.PoolMkt, "mta3.concord.test")
		for _, x := range []*model.EgressIP{&mta2IP, &mta1IP, &mta3IP} {
			require.NoError(t, store.PutEgressIP(ctx, *x))
		}
		got, err := store.ListEgressIPs(ctx)
		require.NoError(t, err)
		require.Len(t, got, 3)
		assert.Equal(t, []string{"mta3.concord.test", "mta1.concord.test", "mta2.concord.test"},
			[]string{got[0].Hostname, got[1].Hostname, got[2].Hostname}, "by pool, then address")
		assert.Equal(t, mta3IP.IP, got[0].IP)
		sameTime(t, at(0), got[1].WarmupStartedAt, "warmup start round-trips")
		sameTime(t, day, got[1].StageDay, "stage day round-trips")

		upd := mta2IP
		upd.ID = newUUID(t) // the stored ID wins
		upd.Status, upd.Pool, upd.WarmupStage = model.EgressPaused, model.PoolProbation, 4
		require.NoError(t, store.PutEgressIP(ctx, upd))
		got, err = store.ListEgressIPs(ctx)
		require.NoError(t, err)
		require.Len(t, got, 3)
		assert.Equal(t, mta2IP.IP, got[1].IP, "mkt, probation, tx")
		assert.Equal(t, mta2IP.ID, got[1].ID)
		assert.Equal(t, model.EgressPaused, got[1].Status)
		assert.Equal(t, model.PoolProbation, got[1].Pool)
		assert.Equal(t, 4, got[1].WarmupStage)
	})

	t.Run("invalid and conflicting", func(t *testing.T) {
		t.Parallel()
		s := newStore(t)
		ctx := t.Context()
		bad := ip(t, "203.0.113.10", "gold", "mta1.concord.test")
		require.ErrorIs(t, s.PutEgressIP(ctx, bad), model.ErrInvalid)
		noID := ip(t, "203.0.113.10", model.PoolTx, "mta1.concord.test")
		noID.ID = model.NilUUID
		require.ErrorIs(t, s.PutEgressIP(ctx, noID), model.ErrInvalid)
		require.NoError(t, s.PutEgressIP(ctx, ip(t, "203.0.113.10", model.PoolTx, "mta1.concord.test")))
		require.ErrorIs(t, s.PutEgressIP(ctx, ip(t, "203.0.113.11", model.PoolTx, "mta1.concord.test")), model.ErrConflict,
			"hostnames are unique")
		_, err := s.DecideWarmup(ctx, model.WarmupDecision{})
		require.ErrorIs(t, err, model.ErrInvalid)
	})

	t.Run("a day is decided once", func(t *testing.T) {
		t.Parallel()
		store := newStore(t)
		ctx := t.Context()
		warmingIP := ip(t, "203.0.113.30", model.PoolMkt, "mta4.concord.test")
		warmingIP.WarmupStage = 2
		require.NoError(t, store.PutEgressIP(ctx, warmingIP))
		next := day.AddDate(0, 0, 1)
		decision := model.WarmupDecision{
			IPID: warmingIP.ID, Day: next, FromStage: 2, ToStage: 3, Status: model.EgressWarming,
			Verdict: model.WarmupAdvance, DailyCap: 300, Outcomes: model.OutcomeCounts{Delivered: 200}, DecidedAt: at(60),
		}
		var wins atomic.Int32
		var wg sync.WaitGroup
		for range 6 {
			wg.Go(func() {
				ok, err := store.DecideWarmup(ctx, decision)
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

		got, err := store.ListEgressIPs(ctx)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, 3, got[0].WarmupStage)
		sameTime(t, next, got[0].StageDay, "the decided day")

		stale := decision
		stale.Day = next.AddDate(0, 0, 1)
		ok, err := store.DecideWarmup(ctx, stale)
		require.NoError(t, err)
		assert.False(t, ok, "the stage moved since")

		last := model.WarmupDecision{
			IPID: warmingIP.ID, Day: next.AddDate(0, 0, 1), FromStage: 3, ToStage: 4, Status: model.EgressActive,
			Verdict: model.WarmupAdvance, DailyCap: 500, DecidedAt: at(120),
		}
		ok, err = store.DecideWarmup(ctx, last)
		require.NoError(t, err)
		assert.True(t, ok)
		got, err = store.ListEgressIPs(ctx)
		require.NoError(t, err)
		assert.Equal(t, model.EgressActive, got[0].Status)

		unknown := last
		unknown.IPID, unknown.Day = newUUID(t), unknown.Day.AddDate(0, 0, 1)
		ok, err = store.DecideWarmup(ctx, unknown)
		require.NoError(t, err)
		assert.False(t, ok)
	})
}
