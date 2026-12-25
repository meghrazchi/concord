package mcpserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/mcpserver"
	"github.com/meghrazchi/concord/internal/tools/toolstest"
)

type env struct {
	fake   *toolstest.Core
	url    string
	client *http.Client // the test server's own client, never the default
}

func newEnv(t *testing.T, configure func(*toolstest.Core)) *env {
	t.Helper()
	return newEnvWith(t, configure, 0)
}

func newEnvWith(t *testing.T, configure func(*toolstest.Core), elicitTimeout time.Duration) *env {
	t.Helper()
	fake := toolstest.NewCore()
	fake.Seed()
	if configure != nil {
		configure(fake)
	}
	coreSrv := fake.Serve(t)
	core := tools.NewCore(coreSrv.Client(), coreSrv.URL)
	reg, err := tools.NewDefaultRegistry(core)
	require.NoError(t, err)
	inv := tools.NewInvoker(reg, core.Audit, tools.InvokerOptions{})
	server, err := mcpserver.New(mcpserver.Config{
		PublicURL:      "https://mcp.concord.example/",
		AllowedOrigins: []string{"https://app.example.com"},
		ElicitTimeout:  elicitTimeout,
	}, inv, tools.NewAuthenticator(core.Credentials, nil), nil)
	require.NoError(t, err)
	mux := http.NewServeMux()
	server.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	assert.Equal(t, "https://mcp.concord.example/.well-known/oauth-protected-resource/mcp", server.ResourceMetadataURL())
	assert.NotNil(t, server.Handler())
	assert.NotNil(t, server.MetadataHandler())
	return &env{fake: fake, url: srv.URL, client: srv.Client()}
}

type bearer struct {
	key  string
	base http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	authn.SetBearerToken(r.Header, b.key)
	return b.base.RoundTrip(r)
}

func connectClient(t *testing.T, e *env, key string, opts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, opts)
	cs, err := c.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   e.url + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{key: key, base: e.client.Transport}},
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	res, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)
	names := make([]string, 0, len(res.Tools))
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	return names
}

type toolError struct {
	IsError    bool   `json:"is_error"`
	Reason     string `json:"reason"`
	Fix        string `json:"fix"`
	RetryAfter int    `json:"retry_after"`
}

func callError(t *testing.T, res *mcp.CallToolResult) toolError {
	t.Helper()
	require.True(t, res.IsError)
	require.Len(t, res.Content, 1)
	var te toolError
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &te))
	return te
}

func TestConformanceListAndCall(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)

	all := connectClient(t, testEnv, testEnv.fake.AddKey(t, authn.KindMCP, toolstest.AllToolScopes...), nil)
	init := all.InitializeResult()
	require.NotNil(t, init)
	assert.Equal(t, "concord", init.ServerInfo.Name)
	assert.Contains(t, init.Instructions, "untrusted_content")
	assert.Equal(t, []string{
		"audiences.list", "audit.list", "campaigns.create_draft", "campaigns.get", "campaigns.list", "contacts.get", "contacts.list", "contacts.upsert", "credits.get",
		"deliverability.dmarc_summary", "deliverability.health", "deliverability.tls_summary",
		"domains.apply_dns", "domains.dispute_open", "domains.get", "domains.get_dns_plan", "domains.rotate_dkim", "domains.update_settings", "domains.verify_dns",
		"emails.search",
		"inbox.create_alias", "inbox.create_mailbox", "inbox.list_aliases", "inbox.list_inbound_routes", "inbox.list_mailboxes",
		"messages.get_status", "messages.lint", "schedules.cancel", "schedules.create", "schedules.list", "send.transactional", "settings.get", "settings.list", "settings.update", "suppressions.check", "templates.validate", "usage.get",
	}, toolNames(t, all))

	dnsOnly := connectClient(t, testEnv, testEnv.fake.AddKey(t, authn.KindLive, "dns:read"), nil)
	assert.Equal(t, []string{"domains.get", "domains.get_dns_plan", "domains.verify_dns"}, toolNames(t, dnsOnly), "filtered by scope")
	res, err := dnsOnly.CallTool(t.Context(), &mcp.CallToolParams{Name: "send.transactional", Arguments: map[string]any{}})
	require.Error(t, err, "hidden tools cannot be called")
	assert.Nil(t, res)

	res, err = all.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "domains.get_dns_plan", Arguments: map[string]any{"domain": "example.org"},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	out, ok := res.StructuredContent.(map[string]any)
	require.True(t, ok, "structured content: %T", res.StructuredContent)
	assert.Equal(t, "dom_b", out["domain"].(map[string]any)["id"])
	assert.Contains(t, res.Content[0].(*mcp.TextContent).Text, `"records"`)

	res, err = all.CallTool(t.Context(), &mcp.CallToolParams{Name: "messages.get_status", Arguments: map[string]any{"message_id": "msg_9"}})
	require.NoError(t, err)
	te := callError(t, res)
	assert.Equal(t, "NOT_FOUND", te.Reason)
	assert.Equal(t, "message not found", te.Fix)

	res, err = all.CallTool(t.Context(), &mcp.CallToolParams{Name: "suppressions.check", Arguments: map[string]any{"email": 7}})
	require.NoError(t, err)
	assert.Equal(t, "INVALID_ARGUMENT", callError(t, res).Reason, "schema validation")

	tl := toolsByName(t, all)["send.transactional"]
	require.NotNil(t, tl.Annotations)
	assert.False(t, tl.Annotations.ReadOnlyHint)
	assert.True(t, *tl.Annotations.OpenWorldHint)
	assert.True(t, toolsByName(t, all)["suppressions.check"].Annotations.ReadOnlyHint)

	audits := testEnv.fake.Audits()
	actions := make([]string, 0, len(audits))
	for _, a := range audits {
		actions = append(actions, a.GetAction()+" "+a.GetToolName()+" "+a.GetResultReason())
	}
	assert.Equal(t, []string{
		"mcp.tool_call domains.get_dns_plan OK",
		"mcp.tool_call messages.get_status NOT_FOUND",
		"mcp.tool_call suppressions.check INVALID_ARGUMENT",
	}, actions)
}

func toolsByName(t *testing.T, cs *mcp.ClientSession) map[string]*mcp.Tool {
	t.Helper()
	res, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)
	m := map[string]*mcp.Tool{}
	for _, tl := range res.Tools {
		m[tl.Name] = tl
	}
	return m
}

func sendArgs(n int, confirm bool) map[string]any {
	to := make([]any, n)
	for i := range to {
		to[i] = fmt.Sprintf("u%d@example.net", i)
	}
	args := map[string]any{"from": "app@example.com", "to": to, "subject": "Hi", "text": "Hello", "idempotency_key": "k1"}
	if confirm {
		args["confirm"] = true
	}
	return args
}

func TestConformanceBudgetExhausted(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *toolstest.Core) { c.Budget = 2 })
	cs := connectClient(t, e, e.fake.AddKey(t, authn.KindMCP, toolstest.AllToolScopes...), nil)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "send.transactional", Arguments: sendArgs(2, false)})
	require.NoError(t, err)
	require.False(t, res.IsError)
	assert.Equal(t, "queued", res.StructuredContent.(map[string]any)["status"])

	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "send.transactional", Arguments: sendArgs(1, false)})
	require.NoError(t, err)
	te := callError(t, res)
	assert.Equal(t, "QUOTA_EXCEEDED", te.Reason)
	assert.Equal(t, 3600, te.RetryAfter)
}

func TestConformanceElicitation(t *testing.T) {
	t.Parallel()
	elicit := func(action string, confirm bool) *mcp.ClientOptions {
		return &mcp.ClientOptions{ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			if !strings.Contains(req.Params.Message, "11 recipients") {
				return nil, fmt.Errorf("unexpected prompt %q", req.Params.Message)
			}
			return &mcp.ElicitResult{Action: action, Content: map[string]any{"confirm": confirm}}, nil
		}}
	}
	failing := func(err error) *mcp.ClientOptions {
		return &mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return nil, err
		}}
	}
	unsupported := &jsonrpc.Error{Code: mcpserver.CodeElicitationUnsupported, Message: "cannot prompt"}
	urlOnly := &mcp.ClientOptions{
		Capabilities: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{URL: &mcp.URLElicitationCapabilities{}}},
		ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return nil, errors.New("url only")
		},
	}
	// A user who never answers. The server gives up after its timeout
	// (50 ms here) and cancels the request, but the cancellation is a
	// notification the SDK may not deliver, and while this handler runs
	// the client does not read the tool's result. So the handler also
	// gives up, well after the server's timeout, instead of hanging the
	// test until the package timeout.
	unanswered := &mcp.ClientOptions{ElicitationHandler: func(ctx context.Context, _ *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
			return nil, errors.New("the user did not answer")
		}
	}}
	cases := []struct {
		name    string
		opts    *mcp.ClientOptions
		timeout time.Duration
		confirm bool
		reason  string
		want    string
		sends   int
	}{
		{"accepted", elicit("accept", true), 0, false, "", "", 1},
		{"unchecked", elicit("accept", false), 0, true, "INVALID_ARGUMENT", "declined", 0},
		{"declined", elicit("decline", false), 0, true, "INVALID_ARGUMENT", "declined", 0},
		{"no elicitation support", nil, 0, false, "INVALID_ARGUMENT", "CONFIRMATION_REQUIRED", 0},
		{"no elicitation support, confirmed", nil, 0, true, "", "", 1},
		{"form mode unsupported, confirmed", urlOnly, 0, true, "", "", 1},
		{"elicitation error fails closed", failing(errors.New("boom")), 0, true, "UNAVAILABLE", "nothing was sent", 0},
		{"client reports unsupported", failing(unsupported), 0, false, "INVALID_ARGUMENT", "CONFIRMATION_REQUIRED", 0},
		{"client reports unsupported, confirmed", failing(unsupported), 0, true, "", "", 1},
		{"unanswered prompt times out", unanswered, 50 * time.Millisecond, true, "INVALID_ARGUMENT", "declined", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testEnv := newEnvWith(t, nil, tc.timeout)
			cs := connectClient(t, testEnv, testEnv.fake.AddKey(t, authn.KindMCP, toolstest.AllToolScopes...), tc.opts)
			res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "send.transactional", Arguments: sendArgs(11, tc.confirm)})
			require.NoError(t, err)
			if tc.want == "" {
				assert.False(t, res.IsError)
			} else {
				te := callError(t, res)
				assert.Equal(t, tc.reason, te.Reason)
				assert.Contains(t, te.Fix, tc.want)
			}
			assert.Len(t, testEnv.fake.Sends(), tc.sends)
		})
	}
}

// reply is a fully read HTTP response.
type reply struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

func do(t *testing.T, client *http.Client, method, url string, h map[string]string, body string) reply {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	require.NoError(t, err)
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return reply{StatusCode: resp.StatusCode, Header: resp.Header, Body: raw}
}

const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"raw","version":"1"}}}`

func mcpHeaders(key string) map[string]string {
	h := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
	if key != "" {
		h["Authorization"] = "Bearer " + key
	}
	return h
}

func TestHTTPAuthAndOrigin(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	mcpKey := testEnv.fake.AddKey(t, authn.KindMCP, "dns:read")
	smtpKey := testEnv.fake.AddKey(t, authn.KindSMTP, "dns:read")
	unknown := toolstest.NewKey(t, authn.KindMCP)
	meta := `resource_metadata="https://mcp.concord.example/.well-known/oauth-protected-resource/mcp"`

	cases := []struct {
		name   string
		header map[string]string
		status int
		auth   string
	}{
		{"no bearer", mcpHeaders(""), http.StatusUnauthorized, "Bearer " + meta},
		{"malformed", map[string]string{"Authorization": "Basic abc"}, http.StatusUnauthorized, `Bearer error="invalid_token", ` + meta},
		{"unknown key", mcpHeaders(unknown), http.StatusUnauthorized, `Bearer error="invalid_token", ` + meta},
		{"smtp key", mcpHeaders(smtpKey), http.StatusUnauthorized, `Bearer error="invalid_token", ` + meta},
		{"foreign origin", merge(mcpHeaders(mcpKey), "Origin", "https://evil.example"), http.StatusForbidden, ""},
		{"null origin", merge(mcpHeaders(mcpKey), "Origin", "null"), http.StatusForbidden, ""},
		{"allowed origin", merge(mcpHeaders(mcpKey), "Origin", "https://APP.example.com"), http.StatusOK, ""},
		{"no origin", mcpHeaders(mcpKey), http.StatusOK, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := do(t, testEnv.client, http.MethodPost, testEnv.url+"/mcp", tc.header, initBody)
			assert.Equal(t, tc.status, resp.StatusCode)
			assert.Equal(t, tc.auth, resp.Header.Get("WWW-Authenticate"))
		})
	}

	t.Run("body limit", func(t *testing.T) {
		t.Parallel()
		big := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"x":"` + strings.Repeat("a", mcpserver.DefaultMaxBodyBytes) + `"}}`
		resp := do(t, testEnv.client, http.MethodPost, testEnv.url+"/mcp", mcpHeaders(mcpKey), big)
		assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
	})
}

func merge(h map[string]string, k, v string) map[string]string {
	h[k] = v
	return h
}

func TestHTTPCoreUnavailable(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *toolstest.Core) { c.AuthErr = reason.Errorf(reason.Unavailable, "") })
	resp := do(t, e.client, http.MethodPost, e.url+"/mcp", mcpHeaders(toolstest.NewKey(t, authn.KindMCP)), initBody)
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "1", resp.Header.Get("Retry-After"))
}

func TestSessionBoundToCredential(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	keyA := e.fake.AddKey(t, authn.KindMCP, "dns:read")
	keyB := e.fake.AddKey(t, authn.KindMCP, toolstest.AllToolScopes...)
	resp := do(t, e.client, http.MethodPost, e.url+"/mcp", mcpHeaders(keyA), initBody)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	sid := resp.Header.Get("Mcp-Session-Id")
	require.NotEmpty(t, sid)

	list := `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
	resp = do(t, e.client, http.MethodPost, e.url+"/mcp", merge(mcpHeaders(keyB), "Mcp-Session-Id", sid), list)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "another credential cannot use the session")
}

func TestProtectedResourceMetadata(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		resp := do(t, e.client, http.MethodGet, e.url+path, nil, "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var m map[string]any
		require.NoError(t, json.Unmarshal(resp.Body, &m))
		assert.Equal(t, "https://mcp.concord.example/mcp", m["resource"])
		assert.Equal(t, []any{"header"}, m["bearer_methods_supported"])
		assert.Equal(t, []any{
			"analytics:read", "audit:read", "campaign:draft", "campaign:read", "contact:read", "contact:write", "credits:read", "dns:read", "dns:write", "inbox:read", "inbox:write", "mail:search", "send:read", "send:tx", "settings:read", "settings:write", "suppression:read", "template:write", "usage:read",
		}, m["scopes_supported"])
	}
}

func TestNewRejectsConfig(t *testing.T) {
	t.Parallel()
	reg, err := tools.NewDefaultRegistry(tools.Core{})
	require.NoError(t, err)
	inv := tools.NewInvoker(reg, nil, tools.InvokerOptions{})
	for name, cfg := range map[string]mcpserver.Config{
		"relative URL":   {PublicURL: "/mcp"},
		"ftp URL":        {PublicURL: "ftp://x"},
		"query":          {PublicURL: "https://x/?a=b"},
		"path":           {PublicURL: "https://x/concord"},
		"userinfo":       {PublicURL: "https://u:p@x"},
		"bad origin":     {PublicURL: "https://x", AllowedOrigins: []string{"app.example.com"}},
		"origin w/ path": {PublicURL: "https://x", AllowedOrigins: []string{"https://app.example.com/x"}},
	} {
		_, err := mcpserver.New(cfg, inv, nil, nil)
		require.Error(t, err, name)
	}
}

func TestResultToMCP(t *testing.T) {
	t.Parallel()
	res := mcpserver.ResultToMCP(tools.Result{Content: func() {}})
	require.True(t, res.IsError, "unmarshalable output becomes INTERNAL")
	assert.Contains(t, res.Content[0].(*mcp.TextContent).Text, "INTERNAL")
}
