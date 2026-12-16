//go:build integration

package postgres

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/store/postgres/pgtest"
)

// insufficientPrivilege is the SQLSTATE of a row-level security WITH CHECK
// violation and of a missing table grant.
const insufficientPrivilege = "42501"

// TestEveryTenantTableIsIsolatedInSQL is the SQL layer of the cross-tenant
// isolation suite (PLAN Phase 1 exit). For every table in tenantTables, a
// session bound to organization B cannot read, update, delete or insert a row
// of organization A, and a session bound to A cannot move a row to B. The table
// list is the registry TestRowLevelSecurityIsForcedOnEveryTable keeps
// complete, so a new tenant table is covered by being listed there.
func TestEveryTenantTableIsIsolatedInSQL(t *testing.T) {
	t.Parallel()
	store, db := newStore(t)
	orgA, _, _ := seedTenant(t, store)
	orgB, _, _ := seedTenant(t, store)
	seedMembers(t, db, orgA)
	seedMembers(t, db, orgB)
	app := pgtest.Pool(t, server.AppDSN(db))
	super := pgtest.Pool(t, server.SuperDSN(db))
	uuidA, err := orgUUID(orgA)
	require.NoError(t, err)
	uuidB, err := orgUUID(orgB)
	require.NoError(t, err)

	for _, table := range tenantTables {
		quoted := pgx.Identifier{table}.Sanitize()
		t.Run(table, func(t *testing.T) {
			t.Parallel()
			var rowOfA string // organization A's first row as JSON, the template of a forged insert
			require.NoError(t, super.QueryRow(t.Context(),
				"SELECT to_jsonb(t)::text FROM "+quoted+" t WHERE org_id = $1 LIMIT 1", uuidA).Scan(&rowOfA), "the seed wrote a row of A")

			// Read: B sees no row of A, with or without asking for it.
			require.NoError(t, inTenant(t, app, orgB, func(tx pgx.Tx) error {
				var visible int
				require.NoError(t, tx.QueryRow(t.Context(), "SELECT count(*) FROM "+quoted+" WHERE org_id <> $1", uuidB).Scan(&visible))
				assert.Zero(t, visible, "B sees only its own rows")
				return nil
			}))

			// Update and delete: no row of A is affected (or the grant is missing).
			for _, statement := range []string{
				"UPDATE " + quoted + " SET org_id = org_id WHERE org_id = $1",
				"DELETE FROM " + quoted + " WHERE org_id = $1",
			} {
				err := inTenant(t, app, orgB, func(tx pgx.Tx) error {
					tag, execErr := tx.Exec(t.Context(), statement, uuidA)
					if execErr == nil {
						assert.Zero(t, tag.RowsAffected(), "%s: B affects none of A's rows", statement)
					}
					return execErr
				})
				requireDeniedOrNoop(t, err, statement)
			}

			// Insert a copy of A's row while bound to B: WITH CHECK refuses it. OVERRIDING SYSTEM VALUE lets the copy carry a
			// GENERATED ALWAYS identity column (credit_ledger.seq) so the refusal tested is the policy's, not the column's.
			err := inTenant(t, app, orgB, func(tx pgx.Tx) error {
				_, execErr := tx.Exec(t.Context(), "INSERT INTO "+quoted+" OVERRIDING SYSTEM VALUE SELECT * FROM jsonb_populate_record(NULL::"+quoted+", $1::jsonb)", rowOfA)
				return execErr
			})
			requireSQLState(t, err, "inserting A's row as B")

			// Move: A cannot hand its row to B.
			err = inTenant(t, app, orgA, func(tx pgx.Tx) error {
				_, execErr := tx.Exec(t.Context(), "UPDATE "+quoted+" SET org_id = $1", uuidB)
				return execErr
			})
			requireSQLState(t, err, "moving A's rows to B")
		})
	}
}

// requireSQLState checks that err is a privilege or WITH CHECK refusal.
func requireSQLState(t *testing.T, err error, what string) {
	t.Helper()
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, what)
	assert.Equal(t, insufficientPrivilege, pgErr.Code, what)
}

// requireDeniedOrNoop accepts success (no row affected, asserted by the
// caller) or a privilege refusal, and nothing else.
func requireDeniedOrNoop(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil {
		return
	}
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, what)
	assert.Equal(t, insufficientPrivilege, pgErr.Code, what)
}
