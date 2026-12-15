package mcpserver_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/mcpserver"
	"github.com/meghrazchi/concord/internal/tools/toolstest"
)

const (
	issuer   = "https://console.concord.example"
	resource = "https://mcp.concord.example/mcp"
)

// newOAuthEnv serves /mcp with an authorization server configured, so it
// accepts OAuth access tokens issued for its resource.
func newOAuthEnv(t *testing.T) *env {
	t.Helper()
	fake := toolstest.NewCore()
	fake.Seed()
	coreSrv := fake.Serve(t)
	core := tools.NewCore(coreSrv.Client(), coreSrv.URL)
	reg, err := tools.NewDefaultRegistry(core)
	require.NoError(t, err)
	inv := tools.NewInvoker(reg, core.Audit, tools.InvokerOptions{})
	res, err := mcpserver.ResourceURL("https://mcp.concord.example/")
	require.NoError(t, err)
	require.Equal(t, resource, res)
	s, err := mcpserver.New(mcpserver.Config{
		PublicURL: "https://mcp.concord.example", AuthorizationServers: []string{issuer},
	}, inv, tools.NewResourceAuthenticator(core.Credentials, nil, res), nil)
	require.NoError(t, err)
	mux := http.NewServeMux()
	s.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &env{fake: fake, url: srv.URL, client: srv.Client()}
}

func TestOAuthAccessTokenCallsTools(t *testing.T) {
	t.Parallel()
	testEnv := newOAuthEnv(t)
	tok := testEnv.fake.AddAccessToken(t, resource, "ogr_test", "dns:read")
	cs := connectClient(t, testEnv, tok, nil)
	assert.Equal(t, []string{"domains.get", "domains.get_dns_plan", "domains.verify_dns"}, toolNames(t, cs),
		"an OAuth token sees the tools of its scopes, like a key")
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "domains.get_dns_plan", Arguments: map[string]any{"domain": "example.org"}})
	require.NoError(t, err)
	assert.False(t, res.IsError)
	for _, b := range testEnv.fake.Bearers() {
		assert.Equal(t, tok, b)
	}
	audits := testEnv.fake.Audits()
	require.NotEmpty(t, audits, "the tool call is audited under the token's grant")

	// Keys keep working next to OAuth.
	key := testEnv.fake.AddKey(t, authn.KindMCP, "dns:read")
	assert.NotEmpty(t, toolNames(t, connectClient(t, testEnv, key, nil)))
}

func TestOAuthAccessTokenOfAnotherResource(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	other := e.fake.AddAccessToken(t, "https://other.example/mcp", "ogr_other", "dns:read")
	resp := do(t, e.client, http.MethodPost, e.url+"/mcp", mcpHeaders(other), initBody)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Contains(t, resp.Header.Get("WWW-Authenticate"), `error="invalid_token"`)
	assert.Contains(t, resp.Header.Get("WWW-Authenticate"), `resource_metadata="https://mcp.concord.example/.well-known/oauth-protected-resource/mcp"`)
}

// TestOAuthRefusedWithoutAuthorizationServer: a server without OAuth
// refuses access tokens before asking the core.
func TestOAuthRefusedWithoutAuthorizationServer(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	tok := e.fake.AddAccessToken(t, resource, "ogr_test", "dns:read")
	before := e.fake.AuthCalls()
	resp := do(t, e.client, http.MethodPost, e.url+"/mcp", mcpHeaders(tok), initBody)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, before, e.fake.AuthCalls())
}

// TestSessionBoundToGrant: a session created with one grant's token
// cannot be used with another grant's token.
func TestSessionBoundToGrant(t *testing.T) {
	t.Parallel()
	testEnv := newOAuthEnv(t)
	a := testEnv.fake.AddAccessToken(t, resource, "ogr_a", "dns:read")
	b := testEnv.fake.AddAccessToken(t, resource, "ogr_b", "dns:read")
	refreshed := testEnv.fake.AddAccessToken(t, resource, "ogr_a", "dns:read")
	resp := do(t, testEnv.client, http.MethodPost, testEnv.url+"/mcp", mcpHeaders(a), initBody)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	sid := resp.Header.Get("Mcp-Session-Id")
	require.NotEmpty(t, sid)
	list := `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
	resp = do(t, testEnv.client, http.MethodPost, testEnv.url+"/mcp", merge(mcpHeaders(b), "Mcp-Session-Id", sid), list)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "another grant cannot use the session")
	resp = do(t, testEnv.client, http.MethodPost, testEnv.url+"/mcp", merge(mcpHeaders(refreshed), "Mcp-Session-Id", sid), list)
	assert.Equal(t, http.StatusOK, resp.StatusCode, "a refreshed token of the same grant keeps the session")
}

func TestProtectedResourceMetadataNamesTheAuthorizationServer(t *testing.T) {
	t.Parallel()
	e := newOAuthEnv(t)
	resp := do(t, e.client, http.MethodGet, e.url+"/.well-known/oauth-protected-resource/mcp", nil, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var m map[string]any
	require.NoError(t, json.Unmarshal(resp.Body, &m))
	assert.Equal(t, resource, m["resource"])
	assert.Equal(t, []any{issuer}, m["authorization_servers"])

	_, err := mcpserver.ResourceURL("https://mcp.example/path")
	require.Error(t, err)
}
