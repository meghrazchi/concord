//go:build integration

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/pgtest"
)

// requireDenied checks that err is a PostgreSQL insufficient_privilege
// error (42501).
func requireDenied(t *testing.T, err error, msgAndArgs ...any) {
	t.Helper()
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, msgAndArgs...)
	assert.Equal(t, "42501", pgErr.Code, msgAndArgs...)
}

// asPlatform runs stmt as concord_platform (a superuser connection that
// switches role) and returns its error.
func asPlatform(t *testing.T, superDSN, stmt string) error {
	t.Helper()
	ctx := t.Context()
	super := pgtest.Pool(t, superDSN)
	tx, err := super.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(ctx, `SET LOCAL ROLE concord_platform`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, stmt)
	return err
}

// TestAuditLogsAreAppendOnly checks PLAN.md §3: the runtime roles may insert
// and read audit_logs but never change or remove a row.
func TestAuditLogsAreAppendOnly(t *testing.T) {
	t.Parallel()
	store, db := newStore(t)
	org, _, _ := seedTenant(t, store)
	super := pgtest.Pool(t, server.SuperDSN(db))
	for _, tc := range []struct {
		role, privilege string
		want            bool
	}{
		{"concord_app", "SELECT", true},
		{"concord_app", "INSERT", true},
		{"concord_app", "UPDATE", false},
		{"concord_app", "DELETE", false},
		{"concord_app", "TRUNCATE", false},
		{"concord_platform", "UPDATE", false},
		{"concord_platform", "DELETE", false},
		{"concord_platform", "TRUNCATE", false},
	} {
		var got bool
		require.NoError(t, super.QueryRow(t.Context(),
			`SELECT has_table_privilege($1, 'public.audit_logs', $2)`, tc.role, tc.privilege).Scan(&got))
		assert.Equal(t, tc.want, got, "%s %s on audit_logs", tc.role, tc.privilege)
		var anyColumn bool
		if tc.privilege == "UPDATE" {
			require.NoError(t, super.QueryRow(t.Context(),
				`SELECT has_any_column_privilege($1, 'public.audit_logs', 'UPDATE')`, tc.role).Scan(&anyColumn))
			assert.False(t, anyColumn, "%s has no column-level UPDATE on audit_logs", tc.role)
		}
	}

	app := pgtest.Pool(t, server.AppDSN(db))
	for _, stmt := range []string{
		"UPDATE audit_logs SET action = 'tampered'",
		"DELETE FROM audit_logs",
		"TRUNCATE audit_logs",
	} {
		err := inTenant(t, app, org, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), stmt)
			return err
		})
		requireDenied(t, err, "concord_app: %s", stmt)
		requireDenied(t, asPlatform(t, server.SuperDSN(db), stmt), "concord_platform: %s", stmt)
	}
	page, err := store.Stores().Audit.ListAudit(t.Context(), org, model.AuditFilter{}, model.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, page.Items, 1, "the seeded audit row is intact")
}

// TestUsageDailyIsReadOnlyForTenants checks that tenants read their own
// usage but only the metering function writes it, and that the platform
// role gained nothing beyond metering.
func TestUsageDailyIsReadOnlyForTenants(t *testing.T) {
	t.Parallel()
	store, db := newStore(t)
	orgA, _, _ := seedTenant(t, store)
	orgB, _, _ := seedTenant(t, store)
	ctx := t.Context()
	app := pgtest.Pool(t, server.AppDSN(db))
	orgAUUID, err := orgUUID(orgA)
	require.NoError(t, err)

	for _, stmt := range []string{
		"UPDATE usage_daily SET accepted = 0",
		"DELETE FROM usage_daily",
		"INSERT INTO usage_daily (org_id, day, stream, updated_at) VALUES (current_app_org_id(), current_date + 1, 'transactional', now())",
	} {
		err := inTenant(t, app, orgB, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, stmt)
			return err
		})
		requireDenied(t, err, "concord_app: %s", stmt)
	}
	require.NoError(t, inTenant(t, app, orgB, func(tx pgx.Tx) error {
		var n int
		require.NoError(t, tx.QueryRow(ctx, "SELECT count(*) FROM usage_daily WHERE org_id = $1", orgAUUID).Scan(&n))
		assert.Zero(t, n, "org B reads none of org A's usage")
		require.NoError(t, tx.QueryRow(ctx, "SELECT count(*) FROM usage_daily").Scan(&n))
		assert.Equal(t, 1, n, "org B reads its own usage")
		return nil
	}))

	super := server.SuperDSN(db)
	requireDenied(t, asPlatform(t, super, "SELECT from_address FROM messages"), "platform cannot read message content columns")
	requireDenied(t, asPlatform(t, super, "UPDATE messages SET stream = 'marketing'"), "platform can only set metered_at")
	requireDenied(t, asPlatform(t, super, "SELECT recipient FROM message_events"), "platform cannot read recipients")
	requireDenied(t, asPlatform(t, super, "DELETE FROM usage_daily"), "platform cannot delete usage")

	day := model.UTCDay(time.Now())
	rows, err := store.Stores().Usage.ListUsage(ctx, orgA, model.UsageFilter{From: day.Add(-24 * time.Hour), To: day.Add(24 * time.Hour)})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, model.UsageCounters{Messages: 1, Sent: 1}, rows[0].Counters)
}

// TestMeterUsageCountsRowsWrittenBeforeTheMigration checks the backfill:
// rows that existed before 00007 (metered_at NULL) are metered once.
func TestMeterUsageCountsRowsWrittenBeforeTheMigration(t *testing.T) {
	t.Parallel()
	store, db := newStore(t)
	org, _, _ := seedTenant(t, store)
	super := pgtest.Pool(t, server.SuperDSN(db))
	ctx := t.Context()
	_, err := super.Exec(ctx, "UPDATE messages SET metered_at = NULL")
	require.NoError(t, err)
	_, err = super.Exec(ctx, "UPDATE message_events SET metered_at = NULL")
	require.NoError(t, err)
	_, err = super.Exec(ctx, "DELETE FROM usage_daily")
	require.NoError(t, err)
	r, err := store.Stores().Usage.MeterUsage(ctx, time.Now(), 100)
	require.NoError(t, err)
	assert.Equal(t, model.MeterResult{Messages: 1, Events: 1}, r)
	r, err = store.Stores().Usage.MeterUsage(ctx, time.Now(), 100)
	require.NoError(t, err)
	assert.Equal(t, model.MeterResult{}, r)
	day := model.UTCDay(time.Now())
	rows, err := store.Stores().Usage.ListUsage(ctx, org, model.UsageFilter{From: day.Add(-24 * time.Hour), To: day.Add(24 * time.Hour)})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, model.UsageCounters{Messages: 1, Sent: 1}, rows[0].Counters)
}
