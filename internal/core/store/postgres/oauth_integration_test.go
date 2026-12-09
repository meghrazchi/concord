//go:build integration

package postgres

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/core/store/postgres/pgtest"
)

// newOAuthStore returns the OAuthStore and IdentityStore (both
// concord_identity) over one database, and the database name.
func openOAuthStore(t *testing.T) (*OAuthStore, *IdentityStore, string) {
	t.Helper()
	id, _, db := openIdentityStore(t)
	pool, err := OpenPool(t.Context(), PoolConfig{URL: server.IdentityDSN(db), MaxConns: 40, ApplicationName: "concord-oauth-test"})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return NewOAuthStore(pool, Options{}), id, db
}

func TestOAuthContract(t *testing.T) {
	t.Parallel()
	porttest.RunOAuthStoreSuite(t, func(t *testing.T) (ports.OAuthStore, ports.IdentityStore) {
		t.Helper()
		o, id, _ := openOAuthStore(t)
		return o, id
	})
}

func oauthHash(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

// TestOAuthTenantIsolation: concord_app reaches no OAuth table, and under
// the tenant policy one organization's grants, codes and tokens are
// invisible to another even when asked for by org_id.
func TestOAuthTenantIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, id, db := openOAuthStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	user := model.User{ID: model.NewUserID(model.UUID{7, 1}), Email: "oauth-owner@example.org", CreatedAt: now}
	require.NoError(t, id.CreateUser(ctx, user))
	orgs := map[string]model.OrgID{}
	for i, slug := range []string{"oauth-a", "oauth-b"} {
		org := model.Organization{ID: model.NewOrgID(model.UUID{7, byte(2 + i)}), Slug: slug, Name: slug, CreatedAt: now}
		require.NoError(t, id.CreateOrganization(ctx, org, model.Membership{OrgID: org.ID, UserID: user.ID, Role: model.RoleOwner, CreatedAt: now}))
		orgs[slug] = org.ID
	}
	client := model.OAuthClient{ID: model.NewOAuthClientID(model.UUID{7, 9}), Name: "Agent", RedirectURIs: []string{"https://a.example/cb"}, CreatedAt: now}
	require.NoError(t, store.CreateOAuthClient(ctx, client))
	for i, slug := range []string{"oauth-a", "oauth-b"} {
		grant := model.OAuthGrant{
			ID: model.NewOAuthGrantID(model.UUID{7, byte(20 + i)}), OrgID: orgs[slug], UserID: user.ID, ClientID: client.ID,
			Scopes: []model.Scope{model.ScopeDNSRead}, Resource: "https://mcp.example/mcp", CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		}
		code := model.OAuthCode{
			Hash: oauthHash(slug), GrantID: grant.ID, OrgID: grant.OrgID, ClientID: client.ID, RedirectURI: "https://a.example/cb",
			CodeChallenge: "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM", CreatedAt: now, ExpiresAt: now.Add(time.Minute),
		}
		require.NoError(t, store.CreateOAuthAuthorization(ctx, grant, code))
		require.NoError(t, store.IssueOAuthTokens(ctx, grant.ID, []model.OAuthToken{{
			Hash: oauthHash(slug + "-at"), Kind: model.OAuthAccessToken, GrantID: grant.ID, OrgID: grant.OrgID,
			Scopes: grant.Scopes, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		}}, now))
	}

	app := pgtest.Pool(t, server.AppDSN(db))
	for _, table := range append([]string{"oauth_clients"}, identityTenantTables...) {
		_, err := app.Exec(ctx, "SELECT 1 FROM "+pgx.Identifier{table}.Sanitize()+" LIMIT 1")
		requirePrivilegeDenied(t, err, "concord_app reads "+table)
	}
	// The identity role reaches the concord_app tables of neither tenant.
	ident := pgtest.Pool(t, server.IdentityDSN(db))
	_, err := ident.Exec(ctx, "SELECT 1 FROM credentials LIMIT 1")
	requirePrivilegeDenied(t, err, "concord_identity reads credentials")

	// Under the tenant policy (the migrator role is subject to FORCE ROW
	// LEVEL SECURITY), org B sees none of org A's rows.
	migrator := pgtest.Pool(t, server.MigratorDSN(db))
	a, err := orgUUID(orgs["oauth-a"])
	require.NoError(t, err)
	require.NoError(t, inTenant(t, migrator, orgs["oauth-b"], func(tx pgx.Tx) error {
		for _, table := range identityTenantTables {
			var n int
			require.NoError(t, tx.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()+" WHERE org_id = $1", a).Scan(&n))
			assert.Zero(t, n, "%s: org B reads none of org A's rows", table)
			require.NoError(t, tx.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&n))
			assert.Positive(t, n, "%s: org B sees its own rows", table)
		}
		return nil
	}))
}
