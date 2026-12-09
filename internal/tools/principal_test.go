package tools_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/toolstest"
)

func TestAuthenticatorCaches(t *testing.T) {
	t.Parallel()
	fake := toolstest.NewCore()
	srv := fake.Serve(t)
	core := tools.NewCore(http.DefaultClient, srv.URL)
	clk := clock.NewManual(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	authenticator := tools.NewAuthenticator(core.Credentials, clk)
	key := fake.AddKey(t, authn.KindLive, "dns:read")

	p, err := authenticator.Authenticate(t.Context(), key)
	require.NoError(t, err)
	assert.Equal(t, "org_test", p.OrgID)
	assert.Equal(t, authn.KindLive, p.Kind)
	assert.True(t, p.HasScope("dns:read"))
	assert.False(t, p.HasScope("send:tx"))

	_, err = authenticator.Authenticate(t.Context(), key)
	require.NoError(t, err)
	assert.Equal(t, 1, fake.AuthCalls(), "second call served from the cache")

	fake.Revoke(key)
	clk.Advance(tools.AuthCacheTTL - time.Second)
	_, err = authenticator.Authenticate(t.Context(), key)
	require.NoError(t, err, "still cached")
	clk.Advance(2 * time.Second)
	_, err = authenticator.Authenticate(t.Context(), key)
	require.ErrorIs(t, err, tools.ErrUnauthenticated, "re-checked after the TTL")
	assert.Equal(t, 2, fake.AuthCalls())

	_, err = authenticator.Authenticate(t.Context(), "concord_live_garbage")
	require.ErrorIs(t, err, tools.ErrUnauthenticated)
	assert.Equal(t, 2, fake.AuthCalls(), "malformed keys never reach the core")
}

type stubCreds struct {
	resp *corev1.AuthenticateResponse
	err  error
}

func (s stubCreds) Authenticate(context.Context, *connect.Request[corev1.AuthenticateRequest]) (*connect.Response[corev1.AuthenticateResponse], error) {
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(s.resp), nil
}

func TestAuthenticatorErrors(t *testing.T) {
	t.Parallel()
	key := toolstest.NewKey(t, authn.KindMCP)
	cases := map[string]struct {
		stub stubCreds
		want error
	}{
		"unauthenticated": {stubCreds{err: reason.Errorf(reason.Unauthenticated, "")}, tools.ErrUnauthenticated},
		"core down":       {stubCreds{err: reason.Errorf(reason.Unavailable, "")}, tools.ErrAuthUnavailable},
		"empty principal": {stubCreds{resp: &corev1.AuthenticateResponse{}}, tools.ErrAuthUnavailable},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := tools.NewAuthenticator(tc.stub, nil).Authenticate(t.Context(), key)
			require.ErrorIs(t, err, tc.want)
		})
	}

	t.Run("kinds", func(t *testing.T) {
		t.Parallel()
		for kind, want := range map[corev1.CredentialKind]authn.Kind{
			corev1.CredentialKind_CREDENTIAL_KIND_TEST:        authn.KindTest,
			corev1.CredentialKind_CREDENTIAL_KIND_SMTP:        authn.KindSMTP,
			corev1.CredentialKind_CREDENTIAL_KIND_MCP:         authn.KindMCP,
			corev1.CredentialKind_CREDENTIAL_KIND_UNSPECIFIED: "",
		} {
			stub := stubCreds{resp: &corev1.AuthenticateResponse{Principal: &corev1.Principal{OrgId: "o", CredentialId: "c", Kind: kind}}}
			p, err := tools.NewAuthenticator(stub, nil).Authenticate(t.Context(), key)
			require.NoError(t, err)
			assert.Equal(t, want, p.Kind)
		}
	})
}

func TestKinds(t *testing.T) {
	t.Parallel()
	kinds, err := tools.ParseKinds(" mcp, live ,")
	require.NoError(t, err)
	assert.Equal(t, []authn.Kind{authn.KindMCP, authn.KindLive}, kinds)
	_, err = tools.ParseKinds("mcp,root")
	require.Error(t, err)

	assert.True(t, tools.KindAllowed(authn.KindSMTP, nil))
	assert.True(t, tools.KindAllowed(authn.KindMCP, kinds))
	assert.False(t, tools.KindAllowed(authn.KindSMTP, kinds))
}

func TestResourceAuthenticator(t *testing.T) {
	t.Parallel()
	fake := toolstest.NewCore()
	srv := fake.Serve(t)
	core := tools.NewCore(http.DefaultClient, srv.URL)
	const resource = "https://mcp.concord.example/mcp"
	authenticator := tools.NewResourceAuthenticator(core.Credentials, nil, resource)
	assert.Equal(t, resource, authenticator.Audience())
	assert.Empty(t, tools.NewAuthenticator(core.Credentials, nil).Audience())

	tok := fake.AddAccessToken(t, resource, "ogr_test", "dns:read")
	principal, err := authenticator.Authenticate(t.Context(), tok)
	require.NoError(t, err)
	assert.Empty(t, principal.CredentialID)
	assert.Equal(t, "ogr_test", principal.GrantID)
	assert.Equal(t, "usr_test", principal.UserID)
	assert.Equal(t, "ogr_test", principal.ActorID())
	assert.Equal(t, authn.KindMCP, principal.Kind)

	other := fake.AddAccessToken(t, "https://other.example/mcp", "ogr_other", "dns:read")
	_, err = authenticator.Authenticate(t.Context(), other)
	require.ErrorIs(t, err, tools.ErrUnauthenticated, "issued for another resource")

	calls := fake.AuthCalls()
	for name, bearer := range map[string]string{
		"refresh token": "concord_ort_" + strings.Repeat("A", 43),
		"code":          "concord_oac_" + strings.Repeat("A", 43),
		"short":         "concord_oat_short",
	} {
		_, err = authenticator.Authenticate(t.Context(), bearer)
		require.ErrorIs(t, err, tools.ErrUnauthenticated, name)
	}
	_, err = tools.NewAuthenticator(core.Credentials, nil).Authenticate(t.Context(), tok)
	require.ErrorIs(t, err, tools.ErrUnauthenticated, "no audience: OAuth tokens are refused")
	assert.Equal(t, calls, fake.AuthCalls(), "refused locally, never sent to the core")

	key := fake.AddKey(t, authn.KindMCP, "dns:read")
	principal, err = authenticator.Authenticate(t.Context(), key)
	require.NoError(t, err, "keys keep working")
	assert.Equal(t, principal.CredentialID, principal.ActorID())
}
