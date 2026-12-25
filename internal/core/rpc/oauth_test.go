package rpc_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/oauth"
	rlmem "github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const (
	oauthResource = "https://mcp.example.test/mcp"
	oauthRedirect = "http://127.0.0.1/callback"
	oauthVerifier = "a-pkce-code-verifier-of-at-least-forty-three-characters"
)

// fixedSession is the console session of one verified user.
type fixedSession struct{ user model.User }

func (s fixedSession) Authenticate(_ context.Context, token string) (identity.Current, error) {
	if token != "sess" {
		return identity.Current{}, model.ErrUnauthenticated
	}
	return identity.Current{User: s.user}, nil
}

func (fixedSession) Admit(context.Context, identity.Current, model.Membership) error { return nil }

type oauthEnv struct {
	oauth corev1connect.OAuthServiceClient
	creds corev1connect.CredentialServiceClient
	org   model.OrgID
}

func newOAuthEnv(t *testing.T, accessTokens bool) oauthEnv {
	t.Helper()
	ctx := t.Context()
	clk := clock.NewManual(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	m := memory.New()
	ident := memory.NewIdentity(m.Stores().Organizations)
	ids := idgen.New(clk)
	user := model.User{ID: "usr_01JE5Z3W3Q8V7K2N4M6P8R0T2A", Email: "ann@example.test", CreatedAt: clk.Now(), EmailVerifiedAt: clk.Now()}
	require.NoError(t, ident.CreateUser(ctx, user))
	org := model.OrgID("org_01JE5Z3W3Q8V7K2N4M6P8R0T2A")
	require.NoError(t, ident.CreateOrganization(ctx, model.Organization{ID: org, Slug: "acme", Name: "Acme", DailySendQuota: 10, CreatedAt: clk.Now()},
		model.Membership{OrgID: org, UserID: user.ID, Role: model.RoleOwner, CreatedAt: clk.Now()}))
	svc, err := oauth.New(oauth.Deps{
		Store: memory.NewOAuth(ident), Members: ident, Sessions: fixedSession{user}, Organizations: m.Stores().Organizations, Tx: m, Audit: audit.NewRecorder(ids, clk),
		Limiter: rlmem.New(clk), IDs: ids, Clock: clk, Logger: slog.New(slog.DiscardHandler),
	}, oauth.Config{Resources: []string{oauthResource}})
	require.NoError(t, err)
	console, err := rpc.NewServiceToken(rpc.ConsoleService, consoleToken)
	require.NoError(t, err)
	s := rpc.Services{
		Authenticator: tenantAuth{}, ConsoleAuthenticator: console,
		OAuth: rpc.NewOAuthHandler(svc, nil), Credentials: rpc.NewCredentialHandler(nil, nil),
	}
	if accessTokens {
		s.AccessTokens = svc
	}
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, s))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return oauthEnv{
		oauth: corev1connect.NewOAuthServiceClient(srv.Client(), srv.URL),
		creds: corev1connect.NewCredentialServiceClient(srv.Client(), srv.URL),
		org:   org,
	}
}

func pkceChallenge(v string) string {
	sum := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// tokens runs registration, consent and the code exchange over RPC.
func (e oauthEnv) tokens(t *testing.T) *corev1.ExchangeTokenResponse {
	t.Helper()
	ctx := t.Context()
	clientInfo := &corev1.ClientInfo{Ip: "192.0.2.1", RequestId: "req-1"}
	reg, err := e.oauth.RegisterClient(ctx, withToken(&corev1.RegisterClientRequest{
		Client: clientInfo, ClientName: "Agent", RedirectUris: []string{oauthRedirect}, TokenEndpointAuthMethod: "none",
	}, consoleToken))
	require.NoError(t, err)
	clientID := reg.Msg.GetClient().GetId()
	areq := &corev1.AuthorizationRequest{
		ClientId: clientID, RedirectUri: "http://127.0.0.1:50000/callback", ResponseType: "code",
		CodeChallenge: pkceChallenge(oauthVerifier), CodeChallengeMethod: "S256", Scope: "send:tx dns:read", Resource: oauthResource,
	}
	start, err := e.oauth.StartAuthorization(ctx, withToken(&corev1.StartAuthorizationRequest{Client: clientInfo, SessionToken: "sess", Request: areq}, consoleToken))
	require.NoError(t, err)
	assert.Equal(t, "Agent", start.Msg.GetClient().GetName())
	assert.Equal(t, "ann@example.test", start.Msg.GetUserEmail())
	require.Len(t, start.Msg.GetOrganizations(), 1)
	assert.Equal(t, "Acme", start.Msg.GetOrganizations()[0].GetName())
	assert.Equal(t, []string{"send:tx", "dns:read"}, start.Msg.GetOrganizations()[0].GetGrantableScopes())

	auth, err := e.oauth.Authorize(ctx, withToken(&corev1.AuthorizeRequest{
		Client: clientInfo, SessionToken: "sess", Request: areq, OrgId: string(e.org), Scopes: []string{"send:tx"},
	}, consoleToken))
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:50000/callback", auth.Msg.GetRedirectUri())
	tok, err := e.oauth.ExchangeToken(ctx, withToken(&corev1.ExchangeTokenRequest{
		Client: clientInfo, GrantType: "authorization_code", ClientId: clientID, Code: auth.Msg.GetCode(),
		RedirectUri: "http://127.0.0.1:50000/callback", CodeVerifier: oauthVerifier, Resource: oauthResource,
	}, consoleToken))
	require.NoError(t, err)
	assert.Equal(t, int64(3600), tok.Msg.GetExpiresInSeconds())
	assert.Equal(t, []string{"send:tx"}, tok.Msg.GetScopes())
	assert.Equal(t, oauthResource, tok.Msg.GetResource())

	grants, err := e.oauth.ListGrants(ctx, withToken(&corev1.ListGrantsRequest{SessionToken: "sess"}, consoleToken))
	require.NoError(t, err)
	require.Len(t, grants.Msg.GetGrants(), 1)
	g := grants.Msg.GetGrants()[0]
	assert.Equal(t, clientID, g.GetClientId())
	assert.Equal(t, "Agent", g.GetClientName())
	assert.NotNil(t, g.GetLastUseTime())
	return tok.Msg
}

func (e oauthEnv) authenticate(ctx context.Context, token, resource string) (*corev1.Principal, error) {
	req := withToken(&corev1.AuthenticateRequest{}, token)
	if resource != "" {
		req.Header().Set(authn.ResourceHeader, resource)
	}
	res, err := e.creds.Authenticate(ctx, req)
	if err != nil {
		return nil, err
	}
	return res.Msg.GetPrincipal(), nil
}

func TestOAuthServiceFlow(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t, true)
	ctx := t.Context()
	tok := env.tokens(t)

	p, err := env.authenticate(ctx, tok.GetAccessToken(), oauthResource)
	require.NoError(t, err)
	assert.Equal(t, string(env.org), p.GetOrgId())
	assert.Empty(t, p.GetCredentialId())
	assert.NotEmpty(t, p.GetGrantId())
	assert.Equal(t, "usr_01JE5Z3W3Q8V7K2N4M6P8R0T2A", p.GetUserId())
	assert.Equal(t, corev1.CredentialKind_CREDENTIAL_KIND_MCP, p.GetKind())
	assert.Equal(t, []string{"send:tx"}, p.GetScopes())

	for name, resource := range map[string]string{"no audience": "", "other audience": "https://api.example.test/"} {
		_, err = env.authenticate(ctx, tok.GetAccessToken(), resource)
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
	}
	_, err = env.authenticate(ctx, tok.GetRefreshToken(), oauthResource)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "a refresh token is not a bearer token")

	grants, err := env.oauth.ListGrants(ctx, withToken(&corev1.ListGrantsRequest{SessionToken: "sess"}, consoleToken))
	require.NoError(t, err)
	_, err = env.oauth.RevokeToken(ctx, withToken(&corev1.RevokeTokenRequest{ClientId: grants.Msg.GetGrants()[0].GetClientId(), Token: tok.GetAccessToken()}, consoleToken))
	require.NoError(t, err)
	_, err = env.authenticate(ctx, tok.GetAccessToken(), oauthResource)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	_, err = env.oauth.RevokeGrant(ctx, withToken(&corev1.RevokeGrantRequest{SessionToken: "sess", GrantId: grants.Msg.GetGrants()[0].GetId()}, consoleToken))
	require.NoError(t, err)
	_, err = env.oauth.RevokeGrant(ctx, withToken(&corev1.RevokeGrantRequest{SessionToken: "sess", GrantId: "ogr_nope"}, consoleToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func TestOAuthServiceErrorsCarryTheOAuthCode(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t, true)
	_, err := env.oauth.ExchangeToken(t.Context(), withToken(&corev1.ExchangeTokenRequest{GrantType: "password", ClientId: "ocl_nope"}, consoleToken))
	r, meta, ok := reason.FromError(err)
	require.True(t, ok)
	assert.Equal(t, reason.Unauthenticated, r)
	assert.Equal(t, oauth.ErrInvalidClient, meta[oauth.MetaError])
	assert.Equal(t, "false", meta[oauth.MetaRedirect])

	_, err = env.oauth.StartAuthorization(t.Context(), withToken(&corev1.StartAuthorizationRequest{SessionToken: "sess", Request: &corev1.AuthorizationRequest{}}, consoleToken))
	_, meta, ok = reason.FromError(err)
	require.True(t, ok)
	assert.Equal(t, oauth.ErrInvalidRequest, meta[oauth.MetaError])
	for name, call := range map[string]func() error{
		"register": func() error {
			_, err := env.oauth.RegisterClient(t.Context(), withToken(&corev1.RegisterClientRequest{}, consoleToken))
			return err
		},
		"authorize": func() error {
			_, err := env.oauth.Authorize(t.Context(), withToken(&corev1.AuthorizeRequest{}, consoleToken))
			return err
		},
		"revoke": func() error {
			_, err := env.oauth.RevokeToken(t.Context(), withToken(&corev1.RevokeTokenRequest{}, consoleToken))
			return err
		},
		"list": func() error {
			_, err := env.oauth.ListGrants(t.Context(), withToken(&corev1.ListGrantsRequest{}, consoleToken))
			return err
		},
	} {
		require.Error(t, call(), name)
	}
}

// TestOAuthServiceAuthentication: only the console token reaches the
// service, and without OAuth enabled access tokens authenticate nothing.
func TestOAuthServiceAuthentication(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t, true)
	for name, token := range map[string]string{"none": "", "worker": svcToken, "tenant key": "concord_live_abc"} {
		_, err := e.oauth.ListGrants(t.Context(), withToken(&corev1.ListGrantsRequest{SessionToken: "sess"}, token))
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
	}
	ctx := rpc.WithServicePrincipal(t.Context(), rpc.ServicePrincipal{Name: rpc.WorkerService})
	handler := rpc.NewOAuthHandler(nil, nil)
	for name, call := range map[string]func() error{
		"register": func() error {
			_, err := handler.RegisterClient(ctx, connect.NewRequest(&corev1.RegisterClientRequest{}))
			return err
		},
		"start": func() error {
			_, err := handler.StartAuthorization(ctx, connect.NewRequest(&corev1.StartAuthorizationRequest{}))
			return err
		},
		"authorize": func() error {
			_, err := handler.Authorize(ctx, connect.NewRequest(&corev1.AuthorizeRequest{}))
			return err
		},
		"token": func() error {
			_, err := handler.ExchangeToken(ctx, connect.NewRequest(&corev1.ExchangeTokenRequest{}))
			return err
		},
		"revoke": func() error {
			_, err := handler.RevokeToken(ctx, connect.NewRequest(&corev1.RevokeTokenRequest{}))
			return err
		},
		"list": func() error {
			_, err := handler.ListGrants(ctx, connect.NewRequest(&corev1.ListGrantsRequest{}))
			return err
		},
		"revoke grant": func() error {
			_, err := handler.RevokeGrant(ctx, connect.NewRequest(&corev1.RevokeGrantRequest{}))
			return err
		},
	} {
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(call()), name)
	}
	require.Error(t, rpc.Mount(http.NewServeMux(), rpc.Services{Authenticator: tenantAuth{}, OAuth: handler}))

	off := newOAuthEnv(t, false)
	tok := off.tokens(t)
	_, err := off.authenticate(t.Context(), tok.GetAccessToken(), oauthResource)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "OAuth disabled on the tenant services")
}

type downAccess struct{}

func (downAccess) AuthenticateAccessToken(context.Context, string, string) (model.Principal, error) {
	return model.Principal{}, errors.Join(model.ErrUnavailable, errors.New("store down"))
}

func TestOAuthAccessTokenOutage(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{Authenticator: tenantAuth{}, AccessTokens: downAccess{}, Credentials: rpc.NewCredentialHandler(nil, nil)}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := corev1connect.NewCredentialServiceClient(srv.Client(), srv.URL)
	tok, _, err := authn.NewOAuthToken(authn.OAuthAccess, nil)
	require.NoError(t, err)
	_, err = c.Authenticate(t.Context(), withToken(&corev1.AuthenticateRequest{}, tok))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}
