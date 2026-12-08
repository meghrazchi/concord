package app_test

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

func TestOAuthConfig(t *testing.T) {
	t.Parallel()
	base := map[string]string{
		"CONCORD_STORE_DRIVER": "memory", "CONCORD_RATELIMIT_DRIVER": "memory", "CONCORD_BLOB_DRIVER": "memory",
		"CONCORD_KEYS_DRIVER": "memory", "CONCORD_RESOLVER_DRIVER": "static", "CONCORD_SCAN_DRIVER": "noop",
		"CONCORD_TRANSPORT_DRIVER": "smtp", "CONCORD_CONSOLE_TOKEN": consoleToken,
		"CONCORD_OAUTH_RESOURCES": "https://mcp.concord.example/mcp, http://localhost:8081/mcp",
	}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	cfg, err := load(t, with())
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"no console":     {with("CONCORD_CONSOLE_TOKEN", ""), "OAUTH_RESOURCES"},
		"bad resource":   {with("CONCORD_OAUTH_RESOURCES", "mcp.example"), "OAUTH_RESOURCES"},
		"query":          {with("CONCORD_OAUTH_RESOURCES", "https://mcp.example/mcp?x=1"), "OAUTH_RESOURCES"},
		"prod http":      {with("CONCORD_ENV", "prod", "CONCORD_OAUTH_RESOURCES", "http://mcp.example/mcp"), "OAUTH_RESOURCES"},
		"negative":       {with("CONCORD_OAUTH_ACCESS_TTL", "-1s"), "OAUTH_ACCESS_TTL"},
		"access > grant": {with("CONCORD_OAUTH_ACCESS_TTL", "2h", "CONCORD_OAUTH_GRANT_TTL", "1h", "CONCORD_OAUTH_REFRESH_TTL", "1h"), "OAUTH_ACCESS_TTL"},
	} {
		cfg, err := load(t, tc.env)
		if err == nil {
			err = cfg.Validate()
		}
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), tc.want, name)
	}
}

// TestWireServesOAuth wires the authorization server over the memory
// drivers: OAuthService answers the console token only, access tokens are
// accepted by the tenant services, and the purge job runs.
func TestWireServesOAuth(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.ConsoleToken = consoleToken
	cfg.OAuthResources = "https://mcp.example.test/mcp"
	core, _ := wired(t, cfg)
	require.NotNil(t, core.OAuth)
	stop := core.Start(t.Context(), logging.New(io.Discard, logging.Options{}))
	t.Cleanup(func() { require.NoError(t, stop(context.Background())) })
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)

	c := corev1connect.NewOAuthServiceClient(srv.Client(), srv.URL)
	req := connect.NewRequest(&corev1.RegisterClientRequest{RedirectUris: []string{"http://127.0.0.1/cb"}})
	req.Header().Set("Authorization", "Bearer "+consoleToken)
	res, err := c.RegisterClient(t.Context(), req)
	require.NoError(t, err)
	assert.Contains(t, res.Msg.GetClient().GetId(), "ocl_")

	bad := connect.NewRequest(&corev1.RegisterClientRequest{})
	bad.Header().Set("Authorization", "Bearer "+seedKey)
	_, err = c.RegisterClient(t.Context(), bad)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "a tenant key is not the console")

	// An unknown access token reaches the OAuth check (not the key check).
	creds := corev1connect.NewCredentialServiceClient(srv.Client(), srv.URL)
	tok, _, err := authn.NewOAuthToken(authn.OAuthAccess, nil)
	require.NoError(t, err)
	auth := connect.NewRequest(&corev1.AuthenticateRequest{})
	auth.Header().Set("Authorization", "Bearer "+tok)
	auth.Header().Set(authn.ResourceHeader, "https://mcp.example.test/mcp")
	_, err = creds.Authenticate(t.Context(), auth)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}

func TestWireOAuthOff(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.ConsoleToken = consoleToken
	core, _ := wired(t, cfg)
	assert.Nil(t, core.OAuth)

	cfg = memoryConfig()
	cfg.OAuthResources = "https://mcp.example.test/mcp"
	d, err := app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close(context.Background())) })
	_, err = app.Wire(cfg, d, logging.New(&bytes.Buffer{}, logging.Options{}))
	require.Error(t, err, "OAuth without the console cannot be wired")
}
