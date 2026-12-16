//go:build integration

package postgres

import (
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/store/postgres/pgtest"
)

// tablesKeptAfterPurge are the tables with an org_id column whose rows
// outlive the organization on purpose (docs/COMPLIANCE.md §3: the audit
// log survives organization deletion; the identity event trail is the
// sign-in history of users, which are platform rows; the credit ledger is a
// financial record: append-only, with no foreign key to the organization).
var tablesKeptAfterPurge = []string{"audit_logs", "identity_events", "credit_ledger"}

// TestPurgeOrganizationLeavesNoTenantRowsBehind is the guard of the whole
// class "a new tenant table that the organization purge forgets": it finds
// every table with an org_id column in the catalog, not in a list, seeds the
// tables the seeds know about, purges, and requires that nothing of the
// organization is left except what tablesKeptAfterPurge names. A table
// added later is checked at once; if its rows are not reached by the
// organization's foreign key cascade, the purge function must delete them.
func TestPurgeOrganizationLeavesNoTenantRowsBehind(t *testing.T) {
	t.Parallel()
	store, db := newStore(t)
	org, _, _ := seedTenant(t, store)
	bystander, _, _ := seedTenant(t, store)
	seedMembers(t, db, org)
	seedMembers(t, db, bystander)
	super := pgtest.Pool(t, server.SuperDSN(db))
	orgKey, err := orgUUID(org)
	require.NoError(t, err)

	tables := tablesWithOrgColumn(t, super)
	require.GreaterOrEqual(t, len(tables), len(tenantTables), "the catalog lists at least the known tenant tables")
	for _, table := range tenantTables {
		assert.Contains(t, tables, table, "%s has an org_id column", table)
	}
	rowsOf := func(table string, id any) int {
		var n int
		require.NoError(t, super.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()+" WHERE org_id = $1", id).Scan(&n))
		return n
	}
	for _, table := range []string{"messages", "message_blobs", "domains", "mailboxes", "org_members", "audit_logs"} {
		require.Positive(t, rowsOf(table, orgKey), "%s: the seed wrote a row", table)
	}

	keptBefore := map[string]int{}
	for _, table := range tablesKeptAfterPurge {
		keptBefore[table] = rowsOf(table, orgKey)
	}
	stores := store.Stores()
	deletedAt := time.Now().UTC().Truncate(time.Microsecond)
	_, err = stores.Organizations.MarkOrganizationDeleted(t.Context(), org, deletedAt)
	require.NoError(t, err)
	purged, err := stores.OrganizationPurge.PurgeOrganization(t.Context(), org, deletedAt)
	require.NoError(t, err)
	require.True(t, purged)

	for _, table := range tables {
		switch {
		case slices.Contains(tablesKeptAfterPurge, table):
			assert.Equal(t, keptBefore[table], rowsOf(table, orgKey), "%s: kept on purpose", table)
		default:
			assert.Zero(t, rowsOf(table, orgKey), "%s: the purge left rows of the deleted organization behind", table)
		}
	}
	var n int
	require.NoError(t, super.QueryRow(t.Context(), "SELECT count(*) FROM organizations WHERE id = $1", orgKey).Scan(&n))
	assert.Zero(t, n)

	bystanderKey, err := orgUUID(bystander)
	require.NoError(t, err)
	for _, table := range []string{"messages", "message_blobs", "domains", "mailboxes", "org_members", "audit_logs"} {
		assert.Positive(t, rowsOf(table, bystanderKey), "%s: another organization keeps its rows", table)
	}
}

// tablesWithOrgColumn lists the public tables that have an org_id column.
func tablesWithOrgColumn(t *testing.T, super *pgxpool.Pool) []string {
	t.Helper()
	rows, err := super.Query(t.Context(), `
		SELECT c.table_name FROM information_schema.columns AS c
		JOIN information_schema.tables AS tb ON tb.table_schema = c.table_schema AND tb.table_name = c.table_name
		WHERE c.table_schema = 'public' AND c.column_name = 'org_id' AND tb.table_type = 'BASE TABLE'
		ORDER BY c.table_name`)
	require.NoError(t, err)
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return names
}

// TestOrganizationPurgeFunctionsAreNarrow: the app role may run the two
// purge functions and nothing more; it cannot delete an organization
// itself, and the function refuses an organization that is not due.
func TestOrganizationPurgeFunctionsAreNarrow(t *testing.T) {
	t.Parallel()
	store, db := newStore(t)
	org, _, _ := seedTenant(t, store)
	app := pgtest.Pool(t, server.AppDSN(db))
	orgKey, err := orgUUID(org)
	require.NoError(t, err)

	t.Run("the app role cannot delete organizations", func(t *testing.T) {
		t.Parallel()
		err := inTenant(t, app, org, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), "DELETE FROM organizations WHERE id = $1", orgKey)
			return err
		})
		requirePrivilegeDenied(t, err, "concord_app deletes an organization")
	})
	t.Run("an organization nobody deleted is not purged", func(t *testing.T) {
		t.Parallel()
		var purged bool
		require.NoError(t, app.QueryRow(t.Context(),
			"SELECT concord_purge_and_record_organization($1, now() + interval '1 year')", orgKey).Scan(&purged))
		assert.False(t, purged)
	})
	t.Run("the function ignores another tenant when bound to one", func(t *testing.T) {
		t.Parallel()
		other, _, _ := seedTenant(t, store)
		_, err := store.Stores().Organizations.MarkOrganizationDeleted(t.Context(), other, time.Now().UTC().Add(-time.Hour))
		require.NoError(t, err)
		otherKey, err := orgUUID(other)
		require.NoError(t, err)
		require.NoError(t, inTenant(t, app, org, func(tx pgx.Tx) error {
			var purged bool
			require.NoError(t, tx.QueryRow(t.Context(),
				"SELECT concord_purge_and_record_organization($1, now())", otherKey).Scan(&purged))
			assert.False(t, purged, "a transaction bound to one organization cannot purge another")
			return nil
		}))
	})
	_, err = store.Stores().Organizations.GetOrganization(t.Context(), org)
	require.NoError(t, err, "the organization is still there")
}

// TestOrganizationPurgeRoleIsIsolated: the DELETE rights of the purge belong
// to concord_org_purger, which owns the two functions and cannot log in;
// concord_platform, which owns the other cross-tenant functions, gets none
// of them, and PUBLIC cannot run the purge functions.
func TestOrganizationPurgeRoleIsIsolated(t *testing.T) {
	t.Parallel()
	_, db := newStore(t)
	super := server.SuperDSN(db)
	for _, stmt := range []string{
		"DELETE FROM organizations", "DELETE FROM message_blobs", "SELECT deleted_at FROM organizations", "SELECT org_id FROM message_blobs",
		"SELECT organization_id FROM purged_organizations", "UPDATE purged_organizations SET external_cleanup_done_at = now()",
		"DELETE FROM purged_organizations",
	} {
		requireDenied(t, asPlatform(t, super, stmt), "concord_platform: %s", stmt)
	}
	pool := pgtest.Pool(t, super)
	var canLogin, isSuper, bypassRLS bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT rolcanlogin, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = 'concord_org_purger'`).Scan(&canLogin, &isSuper, &bypassRLS))
	assert.False(t, canLogin)
	assert.False(t, isSuper)
	assert.False(t, bypassRLS)
	for _, function := range []string{
		"concord_list_purgeable_organizations(timestamptz, bigint)", "concord_purge_organization(uuid, timestamptz)", "concord_purge_and_record_organization(uuid, timestamptz)",
		"concord_list_purged_organizations(bigint)", "concord_complete_organization_cleanup(uuid)",
	} {
		var publicExec, appExec bool
		var owner string
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT has_function_privilege('public', $1, 'EXECUTE')`, function).Scan(&publicExec))
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT has_function_privilege('concord_app', $1, 'EXECUTE')`, function).Scan(&appExec))
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT pg_get_userbyid(proowner) FROM pg_proc WHERE oid = $1::regprocedure`, function).Scan(&owner))
		assert.False(t, publicExec, "%s: PUBLIC cannot execute it", function)
		assert.True(t, appExec, "%s: the app role can execute it", function)
		assert.Equal(t, "concord_org_purger", owner, function)
	}
}
