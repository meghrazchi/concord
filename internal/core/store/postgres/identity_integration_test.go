//go:build integration

package postgres

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/core/store/postgres/pgtest"
)

// newIdentityStore returns the tenant Store (concord_app) and the
// IdentityStore (concord_identity) over one fresh database.
func openIdentityStore(t *testing.T) (*IdentityStore, *Store, string) {
	t.Helper()
	s, db := newStore(t)
	pool, err := OpenPool(t.Context(), PoolConfig{URL: server.IdentityDSN(db), MaxConns: 40, ApplicationName: "concord-identity-test"})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return NewIdentityStore(pool, Options{}), s, db
}

func TestIdentityContract(t *testing.T) {
	t.Parallel()
	porttest.RunIdentityStoreSuite(t, func(t *testing.T) (ports.IdentityStore, ports.Stores) {
		t.Helper()
		id, s, _ := openIdentityStore(t)
		return id, s.Stores()
	})
}

func TestIdentityPing(t *testing.T) {
	t.Parallel()
	id, _, _ := openIdentityStore(t)
	require.NoError(t, id.Ping(t.Context()))
}

// requirePrivilegeDenied checks a statement fails with
// insufficient_privilege (42501).
func requirePrivilegeDenied(t *testing.T, err error, what string) {
	t.Helper()
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, what)
	assert.Equal(t, "42501", pgErr.Code, what)
}

// The platform identity tables are not granted to concord_app at all, and
// concord_identity reaches no tenant table except memberships and
// invitations.
func TestIdentityRoleSeparation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	idStore, store, db := openIdentityStore(t)
	app := pgtest.Pool(t, server.AppDSN(db))
	ident := pgtest.Pool(t, server.IdentityDSN(db))

	for _, table := range platformTables {
		_, err := app.Exec(ctx, "SELECT 1 FROM "+table+" LIMIT 1")
		requirePrivilegeDenied(t, err, "concord_app reads "+table)
	}
	_, err := app.Exec(ctx, "INSERT INTO users (id, email, created_at) VALUES (gen_random_uuid(), 'x@example.org', now())")
	requirePrivilegeDenied(t, err, "concord_app writes users")
	for _, table := range []string{"credentials", "domains", "messages", "audit_logs", "organizations"} {
		_, err := ident.Exec(ctx, "SELECT 1 FROM "+table+" LIMIT 1")
		requirePrivilegeDenied(t, err, "concord_identity reads "+table)
	}
	// concord_identity may insert an organization only in a transaction
	// bound to it (IdentityStore.CreateOrganization), and never change one.
	_, err = ident.Exec(ctx, "INSERT INTO organizations (id, slug, name, trust_tier, daily_send_quota, created_at) "+
		"VALUES (gen_random_uuid(), 'rogue', 'Rogue', 'probation', 0, now())")
	requirePrivilegeDenied(t, err, "concord_identity inserts an organization without binding it")
	for _, stmt := range []string{"UPDATE organizations SET name = 'x'", "DELETE FROM organizations"} {
		_, err = ident.Exec(ctx, stmt)
		requirePrivilegeDenied(t, err, "concord_identity: "+stmt)
	}
	_, err = ident.Exec(ctx, "DELETE FROM identity_events")
	requirePrivilegeDenied(t, err, "the identity trail is append-only")
	_, err = app.Exec(ctx, "DELETE FROM org_members")
	requirePrivilegeDenied(t, err, "concord_app cannot change memberships")

	// concord_app sees its own tenant's memberships only.
	orgA := model.Organization{ID: model.NewOrgID(model.UUID{1, 1}), Slug: "org-a", Name: "A", CreatedAt: time.Now()}
	orgB := model.Organization{ID: model.NewOrgID(model.UUID{2, 2}), Slug: "org-b", Name: "B", CreatedAt: time.Now()}
	require.NoError(t, store.Stores().Organizations.CreateOrganization(ctx, orgA))
	require.NoError(t, store.Stores().Organizations.CreateOrganization(ctx, orgB))
	user := model.User{ID: model.NewUserID(model.UUID{3, 3}), Email: "owner@example.org", CreatedAt: time.Now()}
	require.NoError(t, idStore.CreateUser(ctx, user))
	require.NoError(t, idStore.AddMembership(ctx, model.Membership{OrgID: orgA.ID, UserID: user.ID, Role: model.RoleOwner, CreatedAt: time.Now()}))
	require.NoError(t, idStore.AddMembership(ctx, model.Membership{OrgID: orgB.ID, UserID: user.ID, Role: model.RoleAdmin, CreatedAt: time.Now()}))

	count := func(org model.OrgID) int {
		t.Helper()
		var n int
		tx, err := app.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		setting := ""
		if org != "" {
			u, err := orgUUID(org)
			require.NoError(t, err)
			setting = u.String()
		}
		_, err = tx.Exec(ctx, "SELECT set_config('app.current_org_id', $1, true)", setting)
		require.NoError(t, err)
		require.NoError(t, tx.QueryRow(ctx, "SELECT count(*) FROM org_members").Scan(&n))
		return n
	}
	assert.Equal(t, 1, count(orgA.ID), "orgA sees its own membership")
	assert.Equal(t, 1, count(orgB.ID), "orgB sees its own membership")
	assert.Equal(t, 0, count(""), "no tenant: nothing visible")
}
