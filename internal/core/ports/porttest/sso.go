package porttest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func ssoOrganization(t *testing.T, store ports.IdentityStore) model.OrgID {
	t.Helper()
	owner := newUser(t, store)
	org := model.Organization{ID: model.NewOrgID(newUUID(t)), Slug: unique("org-"), Name: "SSO", TrustTier: model.TrustProbation, CreatedAt: base}
	require.NoError(t, store.CreateOrganization(t.Context(), org, model.Membership{OrgID: org.ID, UserID: owner.ID, Role: model.RoleOwner, CreatedAt: base}))
	return org.ID
}

func ssoConfig(t *testing.T, org model.OrgID, domain string, n int) model.SSOConfig {
	t.Helper()
	return model.SSOConfig{
		OrgID: org, Issuer: "https://idp.example", ClientID: "client", ClientSecretSealed: []byte("sealed"), EmailDomain: domain,
		DefaultRole: model.RoleDeveloper, Enabled: true, UpdatedBy: model.NewUserID(newUUID(t)), UpdatedAt: at(n),
	}
}

func runIdentitySSOConfigs(t *testing.T, newStore IdentityFactory) {
	t.Helper()
	ctx := t.Context()
	store, _ := newStore(t)
	first, second := ssoOrganization(t, store), ssoOrganization(t, store)
	domain := unique("sso-") + ".example"

	_, err := store.GetSSOConfig(ctx, first)
	require.ErrorIs(t, err, model.ErrNotFound)
	require.ErrorIs(t, store.DeleteSSOConfig(ctx, first), model.ErrNotFound)
	require.ErrorIs(t, store.PutSSOConfig(ctx, ssoConfig(t, missingOrg(t), domain, 1)), model.ErrNotFound)
	owner := ssoConfig(t, first, domain, 1)
	owner.DefaultRole = model.RoleOwner
	require.ErrorIs(t, store.PutSSOConfig(ctx, owner), model.ErrInvalid)

	config := ssoConfig(t, first, domain, 1)
	require.NoError(t, store.PutSSOConfig(ctx, config))
	config.TrustIDPMFA = true
	require.NoError(t, store.PutSSOConfig(ctx, config))
	got, err := store.GetSSOConfig(ctx, first)
	require.NoError(t, err)
	assert.True(t, got.UpdatedAt.Equal(config.UpdatedAt))
	got.UpdatedAt = config.UpdatedAt
	assert.Equal(t, config, got)

	require.NoError(t, store.PutSSOConfig(ctx, ssoConfig(t, second, domain, 2)))
	listed, err := store.ListSSOConfigsByEmailDomain(ctx, domain)
	require.NoError(t, err)
	require.Len(t, listed, 2)
	assert.Equal(t, second, listed[0].OrgID, "newest first")

	off := ssoConfig(t, second, domain, 3)
	off.Enabled = false
	require.NoError(t, store.PutSSOConfig(ctx, off))
	listed, err = store.ListSSOConfigsByEmailDomain(ctx, domain)
	require.NoError(t, err)
	require.Len(t, listed, 1, "a disabled provider is not offered")
	require.NoError(t, store.DeleteSSOConfig(ctx, first))
	listed, err = store.ListSSOConfigsByEmailDomain(ctx, domain)
	require.NoError(t, err)
	assert.Empty(t, listed)
}

func runIdentitySSOLogins(t *testing.T, newStore IdentityFactory) {
	t.Helper()
	ctx := t.Context()
	store, _ := newStore(t)
	org := ssoOrganization(t, store)
	login := model.SSOLogin{
		StateHash: hashOf(unique("state")), OrgID: org, Nonce: "nonce", CodeVerifier: "verifier-verifier-verifier-verifier-verifier",
		CreatedAt: at(0), ExpiresAt: at(600),
	}
	require.NoError(t, store.CreateSSOLogin(ctx, login))
	require.ErrorIs(t, store.CreateSSOLogin(ctx, login), model.ErrConflict)
	bad := login
	bad.StateHash = []byte("short")
	require.ErrorIs(t, store.CreateSSOLogin(ctx, bad), model.ErrInvalid)
	orphan := login
	orphan.StateHash, orphan.OrgID = hashOf(unique("state")), missingOrg(t)
	require.ErrorIs(t, store.CreateSSOLogin(ctx, orphan), model.ErrNotFound)

	// Of concurrent consumers exactly one wins.
	const racers = 8
	errs := race(racers, func(int) error { return errOf(store.ConsumeSSOLogin(ctx, login.StateHash, at(1))) })
	exactlyOneWins(t, errs, model.ErrNotFound)

	expired := login
	expired.StateHash = hashOf(unique("state"))
	require.NoError(t, store.CreateSSOLogin(ctx, expired))
	_, err := store.ConsumeSSOLogin(ctx, expired.StateHash, expired.ExpiresAt.Add(time.Second))
	require.ErrorIs(t, err, model.ErrNotFound)

	// A session keeps the organization single sign-on bound it to.
	session := newSession(t, newUser(t, store), 1)
	session.SSOOrgID = org
	require.NoError(t, store.CreateSession(ctx, session))
	got, err := store.GetSessionByTokenHash(ctx, session.TokenHash)
	require.NoError(t, err)
	assert.Equal(t, org, got.SSOOrgID)
}
