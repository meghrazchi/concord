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

// TestDKIMRotationScanPrivileges checks the privileges 00012 grants: the
// scan function runs as concord_platform, which may read the key metadata
// but never a key, and concord_app may only call it.
func TestDKIMRotationScanPrivileges(t *testing.T) {
	t.Parallel()
	_, db := newStore(t)
	super := pgtest.Pool(t, server.SuperDSN(db))
	ctx := t.Context()

	var owner string
	var definer bool
	require.NoError(t, super.QueryRow(ctx, `
		SELECT pg_get_userbyid(proowner), prosecdef FROM pg_proc WHERE proname = 'concord_dkim_rotation_due'`).Scan(&owner, &definer))
	assert.Equal(t, "concord_platform", owner)
	assert.True(t, definer, "the scan runs as its owner")

	for column, want := range map[string]bool{
		"org_id": true, "domain_id": true, "status": true, "created_at": true,
		"activated_at": true, "retired_at": true, "erased_at": true,
		"public_key": false, "private_key_sealed": false, "selector": false,
	} {
		var got bool
		require.NoError(t, super.QueryRow(ctx,
			`SELECT has_column_privilege('concord_platform', 'dkim_keys', $1, 'SELECT')`, column).Scan(&got))
		assert.Equal(t, want, got, "concord_platform SELECT on dkim_keys.%s", column)
	}
	for role, want := range map[string]bool{"concord_app": true, "concord_identity": false} {
		var got bool
		require.NoError(t, super.QueryRow(ctx, `SELECT has_function_privilege($1,
			'concord_dkim_rotation_due(timestamptz, timestamptz, uuid, bigint)', 'EXECUTE')`, role).Scan(&got))
		assert.Equal(t, want, got, "%s EXECUTE on the scan", role)
	}
}

// TestDKIMKeysErasedCheck checks dkim_keys_erased_check on direct SQL: an
// erased key is retired and holds no private key.
func TestDKIMKeysErasedCheck(t *testing.T) {
	t.Parallel()
	s, db := newStore(t)
	org, _, _ := seedTenant(t, s)
	app := pgtest.Pool(t, server.AppDSN(db))
	for name, stmt := range map[string]string{
		"active key without a private key": "UPDATE dkim_keys SET private_key_sealed = NULL",
		"erased active key":                "UPDATE dkim_keys SET private_key_sealed = NULL, erased_at = now()",
		"erased key keeping its key":       "UPDATE dkim_keys SET status = 'retired', erased_at = now()",
	} {
		err := inTenant(t, app, org, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), stmt)
			return err
		})
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr, name)
		assert.Equal(t, "23514", pgErr.Code, name)
	}
	require.NoError(t, inTenant(t, app, org, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "UPDATE dkim_keys SET status = 'retired', retired_at = now(), erased_at = now(), private_key_sealed = NULL")
		return err
	}), "an erased retired key without a private key is valid")
}
