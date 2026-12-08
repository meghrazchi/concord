//go:build integration

package postgres

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/core/store/postgres/pgtest"
)

func TestEgressContract(t *testing.T) {
	t.Parallel()
	porttest.RunEgressStoreSuite(t, func(t *testing.T) ports.EgressStore {
		t.Helper()
		s, _ := newStore(t)
		return s
	})
}

// concord_app reaches the egress inventory only through the functions:
// it can neither read nor change the tables, nor delete an IP or rewrite
// the warmup history.
func TestEgressTablesAreFunctionOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, db := newStore(t)
	day := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	ip := model.EgressIP{
		ID: uuid7(t), IP: netip.MustParseAddr("198.51.100.7"), Pool: model.PoolTx, Hostname: "mta7.concord.test",
		Status: model.EgressWarming, WarmupStartedAt: day, StageDay: day, UpdatedAt: day,
	}
	require.NoError(t, s.PutEgressIP(ctx, ip))
	ok, err := s.DecideWarmup(ctx, model.WarmupDecision{
		IPID: ip.ID, Day: day.AddDate(0, 0, 1), FromStage: 0, ToStage: 1, Status: model.EgressWarming,
		Verdict: model.WarmupAdvance, DailyCap: 100, Outcomes: model.OutcomeCounts{Delivered: 150}, DecidedAt: day.Add(25 * time.Hour),
	})
	require.NoError(t, err)
	require.True(t, ok)

	app := pgtest.Pool(t, server.AppDSN(db))
	for _, stmt := range []string{
		"SELECT 1 FROM egress_ips LIMIT 1",
		"SELECT 1 FROM ip_warmup_daily LIMIT 1",
		"UPDATE egress_ips SET status = 'active'",
		"DELETE FROM egress_ips",
		"DELETE FROM ip_warmup_daily",
	} {
		_, err := app.Exec(ctx, stmt)
		requirePrivilegeDenied(t, err, "concord_app: "+stmt)
	}

	super := pgtest.Pool(t, server.SuperDSN(db))
	var verdict string
	var delivered, toStage int64
	require.NoError(t, super.QueryRow(ctx,
		`SELECT verdict, delivered, to_stage FROM ip_warmup_daily WHERE ip_id = $1`, ip.ID.String()).
		Scan(&verdict, &delivered, &toStage))
	assert.Equal(t, "advance", verdict)
	assert.Equal(t, int64(150), delivered)
	assert.Equal(t, int64(1), toStage)
}
