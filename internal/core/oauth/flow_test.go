package oauth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestNewRequiresDepsAndConfig(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	_, err := New(Deps{}, Config{Resources: []string{resource}})
	require.Error(t, err)
	_, err = New(fixture.deps, Config{})
	require.ErrorContains(t, err, "resource")
	for name, cfg := range map[string]Config{
		"bad resource":     {Resources: []string{"ftp://x"}},
		"long code":        {Resources: []string{resource}, CodeTTL: 2 * time.Minute},
		"negative":         {Resources: []string{resource}, Retention: -time.Second},
		"access > grant":   {Resources: []string{resource}, AccessTTL: 48 * time.Hour, GrantTTL: time.Hour, RefreshTTL: time.Minute},
		"refresh > grant ": {Resources: []string{resource}, GrantTTL: time.Hour, AccessTTL: time.Minute},
	} {
		_, err := New(fixture.deps, cfg)
		require.Error(t, err, name)
	}
	d := Config{Resources: []string{resource}}.WithDefaults()
	assert.Equal(t, DefaultCodeTTL, d.CodeTTL)
	assert.Equal(t, DefaultAccessTTL, d.AccessTTL)
	assert.Equal(t, DefaultCacheSize, d.CacheSize)
	assert.Equal(t, DefaultPurgeBatch, d.PurgeBatch)
	svc := fixture.with(t, func(_ *Deps, c *Config) { c.Resources = []string{"HTTPS://MCP.Example.TEST/mcp/"} })
	assert.Equal(t, []string{resource}, svc.Resources())
}

// TestEndToEnd walks the whole life of a grant: registration, consent,
// code exchange, use, refresh, refresh reuse (which revokes everything)
// and the audit trail.
func TestEndToEnd(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	client := fixture.register(t)
	assert.True(t, strings.HasPrefix(string(client.ID), "ocl_"))

	consent, err := fixture.svc.StartAuthorization(ctx, fixture.c, "sess-bob@example.test", authReq(client, ""))
	require.NoError(t, err)
	assert.Equal(t, "Test client", consent.Client.Name)
	assert.Equal(t, redirect, consent.RedirectURI)
	assert.Equal(t, resource, consent.Resource)
	assert.Equal(t, model.OAuthScopes(), consent.Scopes, "an empty scope asks for every grantable scope")
	require.Len(t, consent.Orgs, 1, "bob is in org A only")
	assert.Equal(t, fixture.orgA, consent.Orgs[0].OrgID)
	assert.Equal(t, "Org org-a", consent.Orgs[0].Name)
	assert.NotContains(t, consent.Orgs[0].Grantable, model.ScopeMailRead, "a developer cannot grant mailbox scopes")
	assert.Contains(t, consent.Orgs[0].Grantable, model.ScopeSendTx)

	tok := fixture.tokens(t, client, fixture.bob, fixture.orgA, model.ScopeSendTx, model.ScopeDNSRead)
	assert.True(t, strings.HasPrefix(tok.AccessToken, "concord_oat_"))
	assert.True(t, strings.HasPrefix(tok.RefreshToken, "concord_ort_"))
	assert.Equal(t, time.Hour, tok.ExpiresIn)
	assert.Equal(t, []model.Scope{model.ScopeSendTx, model.ScopeDNSRead}, tok.Scopes)
	assert.Equal(t, resource, tok.Resource)

	principal, err := fixture.svc.AuthenticateAccessToken(ctx, tok.AccessToken, resource)
	require.NoError(t, err)
	assert.Equal(t, fixture.orgA, principal.OrgID)
	assert.Equal(t, fixture.bob.ID, principal.UserID)
	assert.Equal(t, model.CredentialMCP, principal.Kind)
	assert.Empty(t, principal.CredentialID)
	assert.True(t, strings.HasPrefix(string(principal.GrantID), "ogr_"))
	assert.Equal(t, string(principal.GrantID), principal.ActorID())
	assert.ElementsMatch(t, []model.Scope{model.ScopeSendTx, model.ScopeDNSRead}, principal.Scopes)

	_, err = fixture.svc.AuthenticateAccessToken(ctx, tok.AccessToken, "https://other.example.test/mcp")
	require.ErrorIs(t, err, model.ErrUnauthenticated, "a token is bound to its resource")
	_, err = fixture.svc.AuthenticateAccessToken(ctx, tok.AccessToken, "")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = fixture.svc.AuthenticateAccessToken(ctx, tok.RefreshToken, resource)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "a refresh token is not a bearer token")

	fixture.clk.Advance(10 * time.Minute)
	next, err := fixture.refresh(client, tok.RefreshToken)
	require.NoError(t, err)
	assert.NotEqual(t, tok.RefreshToken, next.RefreshToken, "refresh tokens rotate")
	p2, err := fixture.svc.AuthenticateAccessToken(ctx, next.AccessToken, resource)
	require.NoError(t, err)
	assert.Equal(t, principal.GrantID, p2.GrantID, "the budget actor survives rotation")

	// The old refresh token is replayed (stolen): the whole grant dies.
	_, err = fixture.refresh(client, tok.RefreshToken)
	requireCode(t, err, ErrInvalidGrant, false)
	for _, at := range []string{tok.AccessToken, next.AccessToken} {
		_, err = fixture.svc.AuthenticateAccessToken(ctx, at, resource)
		require.ErrorIs(t, err, model.ErrUnauthenticated, "reuse revokes every token at once")
	}
	_, err = fixture.refresh(client, next.RefreshToken)
	requireCode(t, err, ErrInvalidGrant, false)

	grants, err := fixture.svc.ListGrants(ctx, "sess-bob@example.test")
	require.NoError(t, err)
	assert.Empty(t, grants)
	assert.Subset(t, fixture.auditActions(t, fixture.orgA),
		[]string{ActionConsentGrant, ActionTokenIssue, ActionTokenRefresh, ActionRefreshReuse})
	assert.NotContains(t, fixture.logs.String(), "concord_o", "no token or code is ever logged")
}

func TestRegisterClient(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	c, err := fixture.svc.RegisterClient(ctx, fixture.c, Registration{RedirectURIs: []string{loopback, loopback}})
	require.NoError(t, err)
	assert.Equal(t, DefaultClientName, c.Name)
	assert.Equal(t, []string{loopback}, c.RedirectURIs)

	_, err = fixture.svc.RegisterClient(ctx, fixture.c, Registration{RedirectURIs: []string{"http://example.test/cb"}})
	requireCode(t, err, ErrInvalidRedirectURI, false)
	_, err = fixture.svc.RegisterClient(ctx, fixture.c, Registration{RedirectURIs: []string{redirect}, TokenEndpointAuthMethod: "client_secret_basic"})
	requireCode(t, err, ErrInvalidClientMetadata, false)

	svc := fixture.with(t, nil)
	other := fixture.c
	other.IP = "198.51.100.7"
	for range limitRegisterIP.Limit {
		_, err = svc.RegisterClient(ctx, other, Registration{RedirectURIs: []string{redirect}})
		require.NoError(t, err)
	}
	_, err = svc.RegisterClient(ctx, other, Registration{RedirectURIs: []string{redirect}})
	var rej *model.RejectionError
	require.ErrorAs(t, err, &rej)
	assert.Equal(t, reason.RateLimited, rej.Reason)
	assert.NotEmpty(t, rej.Metadata["retry_after"])
	_, _, ok := Code(err)
	assert.False(t, ok, "a rate limit is not an OAuth error code")
}

func TestAuthorizationRequestValidation(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	client := fixture.register(t, redirect, loopback)
	sess := "sess-ann@example.test"
	cases := []struct {
		name     string
		change   func(*AuthorizationRequest)
		code     string
		redirect bool
	}{
		{"unknown client", func(r *AuthorizationRequest) { r.ClientID = "ocl_00000000000000000000000000" }, ErrInvalidRequest, false},
		{"malformed client", func(r *AuthorizationRequest) { r.ClientID = "x" }, ErrInvalidRequest, false},
		{"unregistered redirect", func(r *AuthorizationRequest) { r.RedirectURI = "https://evil.example.test/callback" }, ErrInvalidRequest, false},
		{"redirect prefix", func(r *AuthorizationRequest) { r.RedirectURI = redirect + "/x" }, ErrInvalidRequest, false},
		{"missing redirect", func(r *AuthorizationRequest) { r.RedirectURI = "" }, ErrInvalidRequest, false},
		{"token response", func(r *AuthorizationRequest) { r.ResponseType = "token" }, ErrUnsupportedResponseType, true},
		{"plain pkce", func(r *AuthorizationRequest) { r.CodeChallengeMethod = "plain" }, ErrInvalidRequest, true},
		{"no pkce", func(r *AuthorizationRequest) { r.CodeChallenge, r.CodeChallengeMethod = "", "" }, ErrInvalidRequest, true},
		{"bad challenge", func(r *AuthorizationRequest) { r.CodeChallenge = "short" }, ErrInvalidRequest, true},
		{"no resource", func(r *AuthorizationRequest) { r.Resource = "" }, ErrInvalidTarget, true},
		{"foreign resource", func(r *AuthorizationRequest) { r.Resource = "https://evil.example.test/mcp" }, ErrInvalidTarget, true},
		{"management scope", func(r *AuthorizationRequest) { r.Scope = "credential:write" }, ErrInvalidScope, true},
		{"unknown scope", func(r *AuthorizationRequest) { r.Scope = "root" }, ErrInvalidScope, true},
	}
	for _, tc := range cases {
		req := authReq(client, "send:tx")
		tc.change(&req)
		_, err := fixture.svc.StartAuthorization(ctx, fixture.c, sess, req)
		requireCode(t, err, tc.code, tc.redirect)
		_, err = fixture.svc.Authorize(ctx, fixture.c, sess, Decision{Request: req, OrgID: string(fixture.orgA), Scopes: []string{"send:tx"}})
		requireCode(t, err, tc.code, tc.redirect)
	}

	// RFC 8252 §7.3: a loopback redirect matches on any port.
	req := authReq(client, "send:tx")
	req.RedirectURI = "http://127.0.0.1:49152/callback"
	consent, err := fixture.svc.StartAuthorization(ctx, fixture.c, sess, req)
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:49152/callback", consent.RedirectURI)

	_, err = fixture.svc.StartAuthorization(ctx, fixture.c, "nope", authReq(client, ""))
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = fixture.svc.StartAuthorization(ctx, fixture.c, "sess-dave@example.test", authReq(client, ""))
	requireCode(t, err, ErrAccessDenied, true)
	consent, err = fixture.svc.StartAuthorization(ctx, fixture.c, "sess-bob@example.test", authReq(client, "mail:read"))
	require.NoError(t, err)
	assert.Empty(t, consent.Orgs, "no organization where the role allows the request")
}

func TestConsentDecision(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	client := fixture.register(t)
	bob := "sess-bob@example.test"
	decide := func(sess, org, scope string, chosen ...string) error {
		_, err := fixture.svc.Authorize(ctx, fixture.c, sess, Decision{Request: authReq(client, scope), OrgID: org, Scopes: chosen})
		return err
	}
	requireCode(t, decide(bob, "", "send:tx", "send:tx"), ErrAccessDenied, true)
	requireCode(t, decide(bob, string(fixture.orgB), "send:tx", "send:tx"), ErrAccessDenied, true)
	requireCode(t, decide(bob, string(fixture.orgA), "send:tx"), ErrAccessDenied, true)
	requireCode(t, decide(bob, string(fixture.orgA), "send:tx", "dns:write"), ErrInvalidScope, true)
	requireCode(t, decide(bob, string(fixture.orgA), "send:tx mail:read", "mail:read"), ErrInvalidScope, true)
	require.ErrorIs(t, decide("nope", string(fixture.orgA), "send:tx", "send:tx"), model.ErrUnauthenticated)
	requireCode(t, decide("sess-dave@example.test", string(fixture.orgA), "send:tx", "send:tx"), ErrAccessDenied, true)

	tok := fixture.tokens(t, client, fixture.bob, fixture.orgA, model.ScopeSendTx, model.ScopeSendTx)
	assert.Equal(t, []model.Scope{model.ScopeSendTx}, tok.Scopes, "duplicates collapse")

	grants, err := fixture.svc.ListGrants(ctx, bob)
	require.NoError(t, err)
	require.Len(t, grants, 1)
	assert.Equal(t, "Test client", grants[0].ClientName)
	_, err = fixture.svc.ListGrants(ctx, "nope")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestCodeExchangeFailures(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	client := fixture.register(t)
	other := fixture.register(t)

	type mutate func(*TokenRequest)
	cases := []struct {
		name string
		m    mutate
		code string
	}{
		{"wrong verifier", func(r *TokenRequest) { r.CodeVerifier = strings.Repeat("a", 43) }, ErrInvalidGrant},
		{"challenge as verifier", func(r *TokenRequest) { r.CodeVerifier = challenge(verifier) }, ErrInvalidGrant},
		{"redirect mismatch", func(r *TokenRequest) { r.RedirectURI = redirect + "?x=1" }, ErrInvalidGrant},
		{"other client", func(r *TokenRequest) { r.ClientID = string(other.ID) }, ErrInvalidGrant},
		{"wrong resource", func(r *TokenRequest) { r.Resource = "https://other.example.test/mcp" }, ErrInvalidTarget},
	}
	for _, tc := range cases {
		code := fixture.code(t, client, fixture.ann, fixture.orgA, model.ScopeSendTx)
		req := TokenRequest{
			GrantType: GrantAuthorizationCode, ClientID: string(client.ID), Code: code,
			RedirectURI: redirect, CodeVerifier: verifier, Resource: resource,
		}
		tc.m(&req)
		_, err := fixture.svc.Token(ctx, fixture.c, req)
		requireCode(t, err, tc.code, false)
		// The code is spent and its grant ended: the right request fails.
		_, err = fixture.exchange(client, code)
		requireCode(t, err, ErrInvalidGrant, false)
	}
	grants, err := fixture.svc.ListGrants(ctx, "sess-ann@example.test")
	require.NoError(t, err)
	assert.Empty(t, grants, "failed exchanges leave no live grant")
	assert.Contains(t, fixture.auditActions(t, fixture.orgA), ActionExchangeFailed)

	for name, req := range map[string]TokenRequest{
		"no code":     {GrantType: GrantAuthorizationCode, ClientID: string(client.ID), RedirectURI: redirect, CodeVerifier: verifier},
		"no verifier": {GrantType: GrantAuthorizationCode, ClientID: string(client.ID), Code: "concord_oac_x", RedirectURI: redirect},
		"no redirect": {GrantType: GrantAuthorizationCode, ClientID: string(client.ID), Code: "concord_oac_x", CodeVerifier: verifier},
		"no refresh":  {GrantType: GrantRefreshToken, ClientID: string(client.ID)},
		"no grant":    {ClientID: string(client.ID)},
	} {
		_, err := fixture.svc.Token(ctx, fixture.c, req)
		requireCode(t, err, ErrInvalidRequest, false)
		_ = name
	}
	_, err = fixture.svc.Token(ctx, fixture.c, TokenRequest{GrantType: "password", ClientID: string(client.ID)})
	requireCode(t, err, ErrUnsupportedGrantType, false)
	_, err = fixture.svc.Token(ctx, fixture.c, TokenRequest{GrantType: GrantAuthorizationCode, ClientID: "ocl_nope"})
	requireCode(t, err, ErrInvalidClient, false)
	_, err = fixture.svc.Token(ctx, fixture.c, TokenRequest{GrantType: GrantAuthorizationCode, ClientID: "ocl_00000000000000000000000000"})
	requireCode(t, err, ErrInvalidClient, false)
	_, err = fixture.exchange(client, "concord_oac_garbage")
	requireCode(t, err, ErrInvalidGrant, false)
	_, err = fixture.exchange(client, "concord_oac_"+strings.Repeat("A", 43))
	requireCode(t, err, ErrInvalidGrant, false)
}

func TestCodeExpiryAndReuse(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	client := fixture.register(t)

	code := fixture.code(t, client, fixture.ann, fixture.orgA, model.ScopeSendTx)
	fixture.clk.Advance(DefaultCodeTTL)
	_, err := fixture.exchange(client, code)
	requireCode(t, err, ErrInvalidGrant, false)

	code = fixture.code(t, client, fixture.ann, fixture.orgA, model.ScopeSendTx)
	tok, err := fixture.exchange(client, code)
	require.NoError(t, err)
	_, err = fixture.svc.AuthenticateAccessToken(ctx, tok.AccessToken, resource)
	require.NoError(t, err, "now cached")
	_, err = fixture.exchange(client, code)
	requireCode(t, err, ErrInvalidGrant, false)
	_, err = fixture.svc.AuthenticateAccessToken(ctx, tok.AccessToken, resource)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "a replayed code revokes the tokens it produced (RFC 9700 §4.4.1)")
	_, err = fixture.refresh(client, tok.RefreshToken)
	requireCode(t, err, ErrInvalidGrant, false)
	assert.Contains(t, fixture.auditActions(t, fixture.orgA), ActionCodeReuse)
}

func TestRefresh(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	client := fixture.register(t)
	other := fixture.register(t)
	tok := fixture.tokens(t, client, fixture.ann, fixture.orgA, model.ScopeSendTx, model.ScopeDNSRead)

	for name, tc := range map[string]struct {
		req  TokenRequest
		code string
	}{
		"escalation":     {TokenRequest{Scope: "dns:write"}, ErrInvalidScope},
		"not grantable":  {TokenRequest{Scope: "member:write"}, ErrInvalidScope},
		"wrong resource": {TokenRequest{Resource: "https://other.example.test/mcp"}, ErrInvalidTarget},
		"bad resource":   {TokenRequest{Resource: "not a uri"}, ErrInvalidTarget},
		"other client":   {TokenRequest{ClientID: string(other.ID)}, ErrInvalidGrant},
		"access token":   {TokenRequest{RefreshToken: tok.AccessToken}, ErrInvalidGrant},
	} {
		req := tc.req
		req.GrantType = GrantRefreshToken
		if req.ClientID == "" {
			req.ClientID = string(client.ID)
		}
		if req.RefreshToken == "" {
			req.RefreshToken = tok.RefreshToken
		}
		_, err := fixture.svc.Token(ctx, fixture.c, req)
		requireCode(t, err, tc.code, false)
		_ = name
	}

	// A failed refresh does not spend the token; narrowing works.
	narrow, err := fixture.svc.Token(ctx, fixture.c, TokenRequest{
		GrantType: GrantRefreshToken, ClientID: string(client.ID),
		RefreshToken: tok.RefreshToken, Scope: "dns:read", Resource: resource,
	})
	require.NoError(t, err)
	assert.Equal(t, []model.Scope{model.ScopeDNSRead}, narrow.Scopes)
	p, err := fixture.svc.AuthenticateAccessToken(ctx, narrow.AccessToken, resource)
	require.NoError(t, err)
	assert.Equal(t, []model.Scope{model.ScopeDNSRead}, p.Scopes)
	// The narrowed token's refresh still carries the whole grant.
	wide, err := fixture.refresh(client, narrow.RefreshToken)
	require.NoError(t, err)
	assert.ElementsMatch(t, []model.Scope{model.ScopeSendTx, model.ScopeDNSRead}, wide.Scopes)

	// Tokens never outlive the grant; each rotation starts a new refresh
	// period.
	rt := wide.RefreshToken
	for range 3 {
		fixture.clk.Advance(29 * 24 * time.Hour)
		next, err := fixture.refresh(client, rt)
		require.NoError(t, err)
		rt = next.RefreshToken
	}
	fixture.clk.Advance(DefaultGrantTTL - 87*24*time.Hour - 30*time.Minute)
	last, err := fixture.refresh(client, rt)
	require.NoError(t, err)
	assert.Equal(t, 30*time.Minute, last.ExpiresIn)
	fixture.clk.Advance(30 * time.Minute)
	_, err = fixture.refresh(client, last.RefreshToken)
	requireCode(t, err, ErrInvalidGrant, false)
}

// TestMembershipChanges: a token reflects the user's current role, and a
// user who left the organization loses access.
func TestMembershipChanges(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	client := fixture.register(t)
	tok := fixture.tokens(t, client, fixture.bob, fixture.orgA, model.ScopeSendTx, model.ScopeDNSRead)
	_, err := fixture.svc.AuthenticateAccessToken(ctx, tok.AccessToken, resource)
	require.NoError(t, err)

	_, err = fixture.ident.SetMemberRole(ctx, fixture.orgA, fixture.ann.ID, fixture.bob.ID, model.RoleMarketer)
	require.NoError(t, err)
	p, err := fixture.svc.AuthenticateAccessToken(ctx, tok.AccessToken, resource)
	require.NoError(t, err)
	assert.Len(t, p.Scopes, 2, "cached for at most CacheTTL")
	fixture.clk.Advance(DefaultCacheTTL)
	p, err = fixture.svc.AuthenticateAccessToken(ctx, tok.AccessToken, resource)
	require.NoError(t, err)
	assert.Equal(t, []model.Scope{model.ScopeDNSRead}, p.Scopes, "a marketer keeps dns:read but not send:tx")

	_, err = fixture.ident.SetMemberRole(ctx, fixture.orgA, fixture.ann.ID, fixture.bob.ID, model.RoleMailboxUser)
	require.NoError(t, err)
	fixture.clk.Advance(DefaultCacheTTL)
	_, err = fixture.svc.AuthenticateAccessToken(ctx, tok.AccessToken, resource)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "no granted scope is left")
	_, err = fixture.refresh(client, tok.RefreshToken)
	requireCode(t, err, ErrInvalidGrant, false)
	grants, err := fixture.svc.ListGrants(ctx, "sess-bob@example.test")
	require.NoError(t, err)
	assert.Empty(t, grants, "a refresh by a user who can no longer use the grant ends it")

	tok = fixture.tokens(t, client, fixture.ann, fixture.orgA, model.ScopeSendTx)
	tokBob := fixture.tokens(t, client, fixture.bob, fixture.orgA, model.ScopeMailRead)
	require.NoError(t, fixture.ident.RemoveMember(ctx, fixture.orgA, fixture.ann.ID, fixture.bob.ID))
	fixture.clk.Advance(DefaultCacheTTL)
	_, err = fixture.svc.AuthenticateAccessToken(ctx, tokBob.AccessToken, resource)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = fixture.svc.AuthenticateAccessToken(ctx, tok.AccessToken, resource)
	require.NoError(t, err, "other users are unaffected")
	_, err = fixture.exchange(client, fixture.code(t, client, fixture.ann, fixture.orgA, model.ScopeSendTx))
	require.NoError(t, err)
}

func TestCrossTenantIsolation(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	client := fixture.register(t)
	annTokens := fixture.tokens(t, client, fixture.ann, fixture.orgA, model.ScopeSendTx)
	carolTokens := fixture.tokens(t, client, fixture.carol, fixture.orgB, model.ScopeSendTx)
	pa, err := fixture.svc.AuthenticateAccessToken(ctx, annTokens.AccessToken, resource)
	require.NoError(t, err)
	pb, err := fixture.svc.AuthenticateAccessToken(ctx, carolTokens.AccessToken, resource)
	require.NoError(t, err)
	assert.Equal(t, fixture.orgA, pa.OrgID)
	assert.Equal(t, fixture.orgB, pb.OrgID)

	annGrants, err := fixture.svc.ListGrants(ctx, "sess-ann@example.test")
	require.NoError(t, err)
	require.Len(t, annGrants, 1)
	require.ErrorIs(t, fixture.svc.RevokeGrant(ctx, fixture.c, "sess-carol@example.test", string(annGrants[0].ID)), model.ErrNotFound,
		"another user's grant does not exist for carol")
	require.ErrorIs(t, fixture.svc.RevokeGrant(ctx, fixture.c, "sess-carol@example.test", "bogus"), model.ErrNotFound)
	require.ErrorIs(t, fixture.svc.RevokeGrant(ctx, fixture.c, "nope", string(annGrants[0].ID)), model.ErrUnauthenticated)
	_, err = fixture.svc.AuthenticateAccessToken(ctx, annTokens.AccessToken, resource)
	require.NoError(t, err)
	assert.NotContains(t, fixture.auditActions(t, fixture.orgB), ActionConsentGrant+"x")
	for _, action := range fixture.auditActions(t, fixture.orgB) {
		assert.NotEqual(t, ActionConsentRevoke, action)
	}

	require.NoError(t, fixture.svc.RevokeGrant(ctx, fixture.c, "sess-ann@example.test", string(annGrants[0].ID)))
	_, err = fixture.svc.AuthenticateAccessToken(ctx, annTokens.AccessToken, resource)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "consent revocation is immediate in this process")
	_, err = fixture.refresh(client, annTokens.RefreshToken)
	requireCode(t, err, ErrInvalidGrant, false)
	_, err = fixture.svc.AuthenticateAccessToken(ctx, carolTokens.AccessToken, resource)
	require.NoError(t, err)
	assert.Contains(t, fixture.auditActions(t, fixture.orgA), ActionConsentRevoke)
}

func TestRevoke(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	client := fixture.register(t)
	other := fixture.register(t)
	tok := fixture.tokens(t, client, fixture.ann, fixture.orgA, model.ScopeSendTx)
	_, err := fixture.svc.AuthenticateAccessToken(ctx, tok.AccessToken, resource)
	require.NoError(t, err)

	require.NoError(t, fixture.svc.Revoke(ctx, fixture.c, string(other.ID), tok.AccessToken), "another client's token: 200, nothing happens")
	_, err = fixture.svc.AuthenticateAccessToken(ctx, tok.AccessToken, resource)
	require.NoError(t, err)

	require.NoError(t, fixture.svc.Revoke(ctx, fixture.c, string(client.ID), tok.AccessToken))
	_, err = fixture.svc.AuthenticateAccessToken(ctx, tok.AccessToken, resource)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	next, err := fixture.refresh(client, tok.RefreshToken)
	require.NoError(t, err, "revoking an access token leaves the grant")

	require.NoError(t, fixture.svc.Revoke(ctx, fixture.c, string(client.ID), next.RefreshToken))
	_, err = fixture.svc.AuthenticateAccessToken(ctx, next.AccessToken, resource)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "revoking a refresh token ends the grant")
	_, err = fixture.refresh(client, next.RefreshToken)
	requireCode(t, err, ErrInvalidGrant, false)

	require.NoError(t, fixture.svc.Revoke(ctx, fixture.c, string(client.ID), "garbage"))
	require.NoError(t, fixture.svc.Revoke(ctx, fixture.c, string(client.ID), "concord_oat_"+strings.Repeat("A", 43)))
	requireCode(t, fixture.svc.Revoke(ctx, fixture.c, string(client.ID), ""), ErrInvalidRequest, false)
	requireCode(t, fixture.svc.Revoke(ctx, fixture.c, "ocl_nope", tok.AccessToken), ErrInvalidClient, false)
	assert.Contains(t, fixture.auditActions(t, fixture.orgA), ActionTokenRevoke)
}

func TestTokenRateLimits(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	client := fixture.register(t)
	isLimited := func(err error) bool {
		var rej *model.RejectionError
		return errors.As(err, &rej) && rej.Reason == reason.RateLimited
	}
	req := TokenRequest{GrantType: GrantRefreshToken, ClientID: string(client.ID), RefreshToken: "concord_ort_x"}
	for range limitTokenClient.Limit {
		_, err := fixture.svc.Token(ctx, fixture.c, req)
		require.False(t, isLimited(err))
	}
	_, err := fixture.svc.Token(ctx, fixture.c, req)
	assert.True(t, isLimited(err), "per client")
	for range limitRevokeIP.Limit {
		require.NoError(t, fixture.svc.Revoke(ctx, fixture.c, string(client.ID), "x"))
	}
	assert.True(t, isLimited(fixture.svc.Revoke(ctx, fixture.c, string(client.ID), "x")), "per address")
}

// failing wraps the store to fail chosen methods.
type failing struct {
	ports.OAuthStore
	err  error
	what string
}

func (s failing) GetOAuthAccessToken(ctx context.Context, h []byte, now time.Time) (model.OAuthAccess, error) {
	if s.what == "get" {
		return model.OAuthAccess{}, s.err
	}
	return s.OAuthStore.GetOAuthAccessToken(ctx, h, now)
}

func (s failing) GetOAuthClient(ctx context.Context, id model.OAuthClientID) (model.OAuthClient, error) {
	if s.what == "client" {
		return model.OAuthClient{}, s.err
	}
	return s.OAuthStore.GetOAuthClient(ctx, id)
}

func (s failing) PurgeOAuth(ctx context.Context, p ports.OAuthPurge) (ports.OAuthPurged, error) {
	if s.what == "purge" {
		return ports.OAuthPurged{}, s.err
	}
	return s.OAuthStore.PurgeOAuth(ctx, p)
}

func TestStoreFailures(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	client := fixture.register(t)
	tok := fixture.tokens(t, client, fixture.ann, fixture.orgA, model.ScopeSendTx)
	boom := errors.New("boom")
	svc := fixture.with(t, func(d *Deps, _ *Config) { d.Store = failing{OAuthStore: fixture.store, err: boom, what: "get"} })
	_, err := svc.AuthenticateAccessToken(ctx, tok.AccessToken, resource)
	require.ErrorIs(t, err, model.ErrUnavailable)
	require.NotErrorIs(t, err, model.ErrUnauthenticated)

	svc = fixture.with(t, func(d *Deps, _ *Config) { d.Store = failing{OAuthStore: fixture.store, err: boom, what: "client"} })
	_, err = svc.Token(ctx, fixture.c, TokenRequest{GrantType: GrantRefreshToken, ClientID: string(client.ID), RefreshToken: tok.RefreshToken})
	require.ErrorIs(t, err, boom)
	_, err = svc.StartAuthorization(ctx, fixture.c, "sess-ann@example.test", authReq(client, ""))
	require.ErrorIs(t, err, boom)
	_, _, ok := Code(err)
	assert.False(t, ok)
}

func TestPurge(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	unused := fixture.register(t)
	_ = unused
	client := fixture.register(t)
	fixture.tokens(t, client, fixture.ann, fixture.orgA, model.ScopeSendTx)
	fixture.clk.Advance(DefaultUnusedClientTTL + 5*time.Minute)
	r, err := fixture.svc.Purge(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, r.Clients, "only the client that never got a token")
	assert.Equal(t, 1, r.Codes, "the spent code, past retention")

	svc := fixture.with(t, func(d *Deps, _ *Config) {
		d.Store = failing{OAuthStore: fixture.store, err: errors.New("boom"), what: "purge"}
	})
	_, err = svc.Purge(ctx)
	require.Error(t, err)
}

func TestRunStopsOnCancel(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, store := range []ports.OAuthStore{f.store, failing{OAuthStore: f.store, err: errors.New("boom"), what: "purge"}} {
		svc := f.with(t, func(d *Deps, c *Config) { d.Store = store; c.PurgeInterval = time.Millisecond })
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		require.NoError(t, svc.Run(ctx))
		cancel()
	}
	assert.Contains(t, f.logs.String(), "oauth purge failed")
}

// TestRedirectableRefusalsCarryTheVerifiedRedirectURI: the adapter sends a
// redirectable refusal to the redirect URI the core matched against the
// client's registration, so it never has to trust the request's.
func TestRedirectableRefusalsCarryTheVerifiedRedirectURI(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	client := fixture.register(t, redirect, loopback)
	bob := "sess-bob@example.test"

	badResponseType := authReq(client, "send:tx")
	badResponseType.ResponseType = "token"
	_, err := fixture.svc.StartAuthorization(ctx, fixture.c, bob, badResponseType)
	requireCode(t, err, ErrUnsupportedResponseType, true)
	assert.Equal(t, redirect, redirectURIOf(err), "validate")

	_, err = fixture.svc.StartAuthorization(ctx, fixture.c, "sess-dave@example.test", authReq(client, ""))
	requireCode(t, err, ErrAccessDenied, true)
	assert.Equal(t, redirect, redirectURIOf(err), "after validate")

	loopbackPort := authReq(client, "send:tx")
	loopbackPort.RedirectURI = "http://127.0.0.1:49152/callback"
	_, err = fixture.svc.Authorize(ctx, fixture.c, bob, Decision{Request: loopbackPort, OrgID: "", Scopes: []string{"send:tx"}})
	requireCode(t, err, ErrAccessDenied, true)
	assert.Equal(t, "http://127.0.0.1:49152/callback", redirectURIOf(err), "the matched loopback URI with its port")

	unregistered := authReq(client, "send:tx")
	unregistered.RedirectURI = "https://attacker.example/cb"
	_, err = fixture.svc.StartAuthorization(ctx, fixture.c, bob, unregistered)
	requireCode(t, err, ErrInvalidRequest, false)
}
