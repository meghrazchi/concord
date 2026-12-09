package model

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOAuthIDs(t *testing.T) {
	t.Parallel()
	uuid := UUID{1, 2, 3}
	c := NewOAuthClientID(uuid)
	assert.Contains(t, string(c), "ocl_")
	parsed, err := ParseOAuthClientID(string(c))
	require.NoError(t, err)
	got, err := parsed.UUID()
	require.NoError(t, err)
	assert.Equal(t, uuid, got)
	_, err = ParseOAuthClientID(string(NewOAuthGrantID(uuid)))
	require.ErrorIs(t, err, ErrInvalid, "a grant ID is not a client ID")

	g := NewOAuthGrantID(uuid)
	assert.Contains(t, string(g), "ogr_")
	pg, err := ParseOAuthGrantID(string(g))
	require.NoError(t, err)
	got, err = pg.UUID()
	require.NoError(t, err)
	assert.Equal(t, uuid, got)
	_, err = ParseOAuthGrantID("ogr_nope")
	require.ErrorIs(t, err, ErrInvalid)
}

func TestOAuthGrantLive(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	g := OAuthGrant{ExpiresAt: now.Add(time.Hour)}
	assert.True(t, g.Live(now))
	assert.False(t, g.Live(now.Add(time.Hour)), "expired at ExpiresAt")
	g.RevokedAt = now
	assert.False(t, g.Live(now))
}

func TestOAuthAccessPrincipal(t *testing.T) {
	t.Parallel()
	a := OAuthAccess{
		Token: OAuthToken{Kind: OAuthAccessToken, Scopes: []Scope{ScopeSendTx}},
		Grant: OAuthGrant{ID: "ogr_x", OrgID: "org_x", UserID: "usr_x", Scopes: []Scope{ScopeSendTx, ScopeDNSRead}},
	}
	p := a.Principal()
	assert.Equal(t, Principal{OrgID: "org_x", Kind: CredentialMCP, Scopes: []Scope{ScopeSendTx}, GrantID: "ogr_x", UserID: "usr_x"}, p)
	p.Scopes[0] = ScopeDNSWrite
	assert.Equal(t, ScopeSendTx, a.Token.Scopes[0], "the principal owns its scopes")
	assert.True(t, OAuthAccessToken.Valid())
	assert.True(t, OAuthRefreshToken.Valid())
	assert.False(t, OAuthTokenKind("code").Valid())
}

func TestOAuthScopes(t *testing.T) {
	t.Parallel()
	scopes := OAuthScopes()
	require.NotEmpty(t, scopes)
	for _, s := range scopes {
		assert.True(t, s.Valid(), s)
		assert.True(t, s.OAuthGrantable(), s)
	}
	for _, s := range []Scope{ScopeSendMkt, ScopeCredentialWrite, ScopeMemberWrite, ScopeWebhookWrite, ScopeSuppressionWrite, ScopeAuditWrite} {
		assert.False(t, s.OAuthGrantable(), "%s is never delegated to an OAuth client", s)
	}
	scopes[0] = "changed"
	assert.NotEqual(t, Scope("changed"), OAuthScopes()[0], "a copy")
}
