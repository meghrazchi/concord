//go:build integration

package postgres

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/pgtest"
)

// pgErrorCode returns the SQLSTATE of err, or "" when it is not a server
// error.
func pgErrorCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// TestCreditLedgerIsAppendOnlyForEveryRole is the migration test of the
// ledger of ADR-027: UPDATE, DELETE and TRUNCATE fail for the application
// role (no privilege) and for the table owner, which the privileges alone
// would let through (the trigger rejects them, with a statement-level
// trigger so an UPDATE that matches no row is refused as well).
func TestCreditLedgerIsAppendOnlyForEveryRole(t *testing.T) {
	t.Parallel()
	store, db := newStore(t)
	org, _, _ := seedTenant(t, store)
	tenant, err := tenantSetting(org)
	require.NoError(t, err)

	statements := map[string]string{
		"UPDATE":                     "UPDATE credit_ledger SET amount = amount + 1",
		"UPDATE that matches no row": "UPDATE credit_ledger SET amount = 1 WHERE false",
		"DELETE":                     "DELETE FROM credit_ledger",
		"DELETE that matches no row": "DELETE FROM credit_ledger WHERE false",
		"TRUNCATE":                   "TRUNCATE credit_ledger",
	}
	roles := map[string]struct {
		dsn  string
		code string
	}{
		"the application role": {server.AppDSN(db), "42501"},
		"the table owner":      {server.MigratorDSN(db), "23001"},
	}
	for roleName, role := range roles {
		pool := pgtest.Pool(t, role.dsn)
		for name, statement := range statements {
			err := inTenant(t, pool, org, func(tx pgx.Tx) error {
				_, err := tx.Exec(t.Context(), statement)
				return err
			})
			require.Error(t, err, "%s: %s must fail", roleName, name)
			if roleName == "the table owner" || name != "UPDATE that matches no row" && name != "DELETE that matches no row" {
				assert.Equal(t, role.code, pgErrorCode(err), "%s: %s", roleName, name)
			}
		}
	}

	super := pgtest.Pool(t, server.SuperDSN(db))
	_, err = super.Exec(t.Context(), "SELECT set_config('app.current_org_id', $1, false)", tenant)
	require.NoError(t, err)
	var enabled string
	require.NoError(t, super.QueryRow(t.Context(),
		`SELECT tgenabled FROM pg_trigger WHERE tgrelid = 'credit_ledger'::regclass AND tgname = 'credit_ledger_append_only'`).Scan(&enabled))
	assert.Equal(t, "A", enabled, "the trigger fires also when session_replication_role is replica")
	var rows int
	require.NoError(t, super.QueryRow(t.Context(), "SELECT count(*) FROM credit_ledger").Scan(&rows))
	assert.Equal(t, 1, rows, "the seed gift survived every attempt")
}

// TestCreditLedgerConstraintsHoldForTheApplicationRole inserts rows the
// store would never write and shows the table refuses them on its own.
func TestCreditLedgerConstraintsHoldForTheApplicationRole(t *testing.T) {
	t.Parallel()
	store, db := newStore(t)
	org, _, _ := seedTenant(t, store)
	orgKey, err := orgUUID(org)
	require.NoError(t, err)
	app := pgtest.Pool(t, server.AppDSN(db))
	const insert = `INSERT INTO credit_ledger (id, org_id, kind, amount, currency, balance_after, actor_type, actor, reason, ticket, reverses, idempotency_key, created_at)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, 0, $5, 'x', $6, $7, $8, gen_random_uuid()::text, now())`
	unknownEntry := uuid.New()
	for name, args := range map[string][]any{
		"a negative gift":                {orgKey, "gift", int64(-1), "usd", "staff", "r", "t", nil},
		"a zero purchase":                {orgKey, "purchase", int64(0), "usd", "stripe", "", "", nil},
		"a usage that adds":              {orgKey, "usage", int64(5), "usd", "system", "", "", nil},
		"an expiry that adds":            {orgKey, "expiry", int64(5), "usd", "system", "", "", nil},
		"a staff gift without a ticket":  {orgKey, "gift", int64(5), "usd", "staff", "r", "", nil},
		"a staff gift without a reason":  {orgKey, "gift", int64(5), "usd", "staff", "", "t", nil},
		"an unknown kind":                {orgKey, "bonus", int64(5), "usd", "staff", "r", "t", nil},
		"a currency in capitals":         {orgKey, "gift", int64(5), "USD", "staff", "r", "t", nil},
		"a reversal that names nothing":  {orgKey, "reversal", int64(-5), "usd", "staff", "r", "t", nil},
		"a gift that reverses":           {orgKey, "gift", int64(5), "usd", "staff", "r", "t", unknownEntry},
		"a reversal of an unknown entry": {orgKey, "reversal", int64(-5), "usd", "staff", "r", "t", unknownEntry},
		"an amount beyond the limit":     {orgKey, "gift", model.MaxCreditAmount + 1, "usd", "staff", "r", "t", nil},
		"a reason longer than 200 chars": {orgKey, "gift", int64(5), "usd", "staff", strings.Repeat("a", 201), "t", nil},
	} {
		err := inTenant(t, app, org, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), insert, args...)
			return err
		})
		require.Error(t, err, name)
		assert.Contains(t, []string{"23514", "23503"}, pgErrorCode(err), "%s: %v", name, err)
	}

	// A row of another tenant is refused by row-level security.
	other, _, _ := seedTenant(t, store)
	otherKey, err := orgUUID(other)
	require.NoError(t, err)
	err = inTenant(t, app, org, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), insert, otherKey, "gift", int64(5), "usd", "staff", "r", "t", nil)
		return err
	})
	assert.Equal(t, "42501", pgErrorCode(err))
}
