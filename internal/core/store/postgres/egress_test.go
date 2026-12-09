package postgres

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

func TestEgressValidationNeedsNoDatabase(t *testing.T) {
	t.Parallel()
	store := offlineStore(t)
	ctx := t.Context()
	day := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	ip := model.EgressIP{
		ID: uuid7(t), IP: netip.MustParseAddr("198.51.100.7"), Pool: model.PoolTx, Hostname: "mta7.concord.test",
		Status: model.EgressWarming, WarmupStartedAt: day, StageDay: day, UpdatedAt: day,
	}
	bad := ip
	bad.Pool = "gold"
	require.ErrorIs(t, store.PutEgressIP(ctx, bad), model.ErrInvalid)
	noID := ip
	noID.ID = model.NilUUID
	require.ErrorIs(t, store.PutEgressIP(ctx, noID), model.ErrInvalid)
	noTime := ip
	noTime.UpdatedAt = time.Time{}
	require.ErrorIs(t, store.PutEgressIP(ctx, noTime), model.ErrInvalid)
	_, err := store.DecideWarmup(ctx, model.WarmupDecision{})
	require.ErrorIs(t, err, model.ErrInvalid)

	require.ErrorIs(t, store.PutEgressIP(ctx, ip), model.ErrUnavailable)
	_, err = store.ListEgressIPs(ctx)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = store.DecideWarmup(ctx, model.WarmupDecision{
		IPID: ip.ID, Day: day, Status: model.EgressWarming, Verdict: model.WarmupHold, DecidedAt: day,
	})
	require.ErrorIs(t, err, model.ErrUnavailable)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, store.PutEgressIP(canceled, ip), context.Canceled)
	_, err = store.ListEgressIPs(canceled)
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.DecideWarmup(canceled, model.WarmupDecision{})
	require.ErrorIs(t, err, context.Canceled)
}

func TestEgressRowConversion(t *testing.T) {
	t.Parallel()
	id := uuid7(t)
	timestamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ip, err := egressFromRow(&storedb.ListEgressIPsRow{
		ID: uuid.UUID(id), Ip: "2001:db8::1", Pool: model.PoolMkt, Hostname: "mta.concord.test", Status: "active",
		WarmupStartedAt: time.Unix(0, 0), WarmupStage: 25, StageDay: "", UpdatedAt: timestamp,
	})
	require.NoError(t, err)
	assert.Equal(t, id, ip.ID)
	assert.True(t, ip.WarmupStartedAt.IsZero(), "the epoch is a missing time")
	assert.True(t, ip.StageDay.IsZero())
	assert.Equal(t, 25, ip.WarmupStage)

	ip, err = egressFromRow(&storedb.ListEgressIPsRow{Ip: "198.51.100.1", WarmupStartedAt: timestamp, StageDay: "2026-01-02", UpdatedAt: timestamp})
	require.NoError(t, err)
	assert.Equal(t, timestamp, ip.WarmupStartedAt)
	assert.Equal(t, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), ip.StageDay)

	_, err = egressFromRow(&storedb.ListEgressIPsRow{Ip: "not-an-ip"})
	require.ErrorIs(t, err, errInternal)
	_, err = egressFromRow(&storedb.ListEgressIPsRow{Ip: "198.51.100.1", StageDay: "02/01/2026"})
	require.ErrorIs(t, err, errInternal)
}
