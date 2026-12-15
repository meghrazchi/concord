package toolsrest_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/toolsrest"
	"github.com/meghrazchi/concord/internal/tools/toolstest"
)

type env struct {
	fake   *toolstest.Core
	url    string
	client *http.Client // the test server's own client, never the default
}

func newEnv(t *testing.T, configure func(*toolstest.Core), cfg toolsrest.Config) *env {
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
	h := toolsrest.NewHandler(inv, tools.NewAuthenticator(core.Credentials, nil), cfg, nil)
	mux := http.NewServeMux()
	mux.Handle("/v1/tools", h)
	mux.Handle("/v1/tools/", h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &env{fake: fake, url: srv.URL, client: srv.Client()}
}

type response struct {
	status int
	header http.Header
	body   map[string]any
	raw    []byte
}

func send(t *testing.T, client *http.Client, method, url, key, ctype, body string, hdr ...string) response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	require.NoError(t, err)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	r := response{status: resp.StatusCode, header: resp.Header, raw: raw}
	_ = json.Unmarshal(raw, &r.body)
	return r
}

func TestListTools(t *testing.T) {
	t.Parallel()
	env := newEnv(t, nil, toolsrest.Config{})
	dnsKey := env.fake.AddKey(t, authn.KindLive, "dns:read")

	cases := []struct {
		format string
		names  []string
		field  string
	}{
		{"", []string{"domains_get", "domains_get_dns_plan", "domains_verify_dns"}, "name"},
		{"anthropic", []string{"domains_get", "domains_get_dns_plan", "domains_verify_dns"}, "name"},
		{"jsonschema", []string{"domains.get", "domains.get_dns_plan", "domains.verify_dns"}, "name"},
	}
	for _, tc := range cases {
		r := send(t, env.client, http.MethodGet, env.url+"/v1/tools?format="+tc.format, dnsKey, "", "")
		require.Equal(t, http.StatusOK, r.status, string(r.raw))
		assert.Equal(t, "application/json", r.header.Get("Content-Type"))
		assert.Equal(t, "no-store", r.header.Get("Cache-Control"))
		assert.NotEmpty(t, r.header.Get("X-Request-Id"))
		var list []map[string]any
		require.NoError(t, json.Unmarshal(r.raw, &list))
		names := make([]string, 0, len(list))
		for _, item := range list {
			names = append(names, item[tc.field].(string))
		}
		assert.Equal(t, tc.names, names, tc.format)
	}

	resp := send(t, env.client, http.MethodGet, env.url+"/v1/tools?format=openai", dnsKey, "", "")
	var list []map[string]any
	require.NoError(t, json.Unmarshal(resp.raw, &list))
	require.Len(t, list, 3)
	assert.Equal(t, "domains_get", list[0]["function"].(map[string]any)["name"])

	resp = send(t, env.client, http.MethodGet, env.url+"/v1/tools?format=xml", dnsKey, "", "")
	assert.Equal(t, http.StatusBadRequest, resp.status)
	assert.Equal(t, "format", resp.body["field"])
	assert.Equal(t, "application/problem+json", resp.header.Get("Content-Type"))

	resp = send(t, env.client, http.MethodGet, env.url+"/v1/tools", "", "", "", "X-Request-Id", "my-req-1")
	assert.Equal(t, http.StatusUnauthorized, resp.status)
	assert.Equal(t, "UNAUTHENTICATED", resp.body["reason"])
	assert.Equal(t, "https://docs.concord.example/errors/unauthenticated", resp.body["type"])
	assert.Equal(t, "my-req-1", resp.body["request_id"])
	assert.Equal(t, "my-req-1", resp.header.Get("X-Request-Id"))

	// A request ID that is not a plain token is replaced, never echoed.
	resp = send(t, env.client, http.MethodGet, env.url+"/v1/tools", "", "", "", "X-Request-Id", "bad id <script>")
	rid, _ := resp.body["request_id"].(string)
	assert.Regexp(t, `^req_[0-9a-f]{32}$`, rid)
	assert.NotContains(t, string(resp.raw), "script")

	resp = send(t, env.client, http.MethodDelete, env.url+"/v1/tools", dnsKey, "", "")
	assert.Equal(t, http.StatusMethodNotAllowed, resp.status)
	assert.Equal(t, "GET", resp.header.Get("Allow"))
}

func TestInvoke(t *testing.T) {
	t.Parallel()
	env := newEnv(t, func(c *toolstest.Core) { c.Budget = 1 }, toolsrest.Config{})
	key := env.fake.AddKey(t, authn.KindLive, toolstest.AllToolScopes...)
	const contentTypeJSON = "application/json"

	resp := send(t, env.client, http.MethodPost, env.url+"/v1/tools/domains.verify_dns:invoke", key, contentTypeJSON, `{"input":{"domain":"example.org"}}`)
	require.Equal(t, http.StatusOK, resp.status, string(resp.raw))
	assert.Equal(t, false, resp.body["is_error"])
	assert.Equal(t, "dom_b", resp.body["content"].(map[string]any)["domain"].(map[string]any)["id"])

	resp = send(t, env.client, http.MethodPost, env.url+"/v1/tools/suppressions_check:invoke", key, "application/json; charset=utf-8", `{"input":{"email":"gone@example.net"}}`)
	require.Equal(t, http.StatusOK, resp.status)
	assert.Equal(t, true, resp.body["content"].(map[string]any)["suppressed"])

	send1 := `{"input":{"from":"app@example.com","to":["a@example.net"],"subject":"s","text":"t","idempotency_key":"k"}}`
	resp = send(t, env.client, http.MethodPost, env.url+"/v1/tools/send.transactional:invoke", key, contentTypeJSON, send1)
	require.Equal(t, false, resp.body["is_error"], string(resp.raw))
	send2 := strings.Replace(send1, `"k"`, `"k2"`, 1)
	resp = send(t, env.client, http.MethodPost, env.url+"/v1/tools/send.transactional:invoke", key, contentTypeJSON, send2)
	require.Equal(t, http.StatusOK, resp.status)
	assert.Equal(t, true, resp.body["is_error"])
	assert.Equal(t, "QUOTA_EXCEEDED", resp.body["reason"])
	assert.InDelta(t, 3600, resp.body["retry_after"], 0)
	assert.Equal(t, "3600", resp.header.Get("Retry-After"))
	assert.Equal(t, resp.body["fix"], resp.body["content"])

	resp = send(t, env.client, http.MethodPost, env.url+"/v1/tools/suppressions.check:invoke", key, contentTypeJSON, `{"input":null}`)
	assert.Equal(t, "INVALID_ARGUMENT", resp.body["reason"], "required email missing")

	audits := env.fake.Audits()
	require.NotEmpty(t, audits)
	for _, a := range audits {
		assert.True(t, strings.HasPrefix(a.GetAction(), "rest.tool_invoke"), a.GetAction())
	}
}

func TestInvokeTransportErrors(t *testing.T) {
	t.Parallel()
	env := newEnv(t, nil, toolsrest.Config{MaxBodyBytes: 64, AllowedKinds: []authn.Kind{authn.KindLive}})
	key := env.fake.AddKey(t, authn.KindLive, "dns:read")
	mcpKey := env.fake.AddKey(t, authn.KindMCP, "dns:read")
	const contentTypeJSON = "application/json"
	cases := []struct {
		name, path, key, ctype, body, method string
		status                               int
		reason                               string
	}{
		{"no suffix", "/v1/tools/domains.verify_dns", key, contentTypeJSON, `{}`, http.MethodPost, 404, "NOT_FOUND"},
		{"unknown tool", "/v1/tools/nope.tool:invoke", key, contentTypeJSON, `{}`, http.MethodPost, 404, "NOT_FOUND"},
		{"wrong kind", "/v1/tools/domains.verify_dns:invoke", mcpKey, contentTypeJSON, `{}`, http.MethodPost, 401, "UNAUTHENTICATED"},
		{"bad content type", "/v1/tools/domains.verify_dns:invoke", key, "text/plain", `{}`, http.MethodPost, 415, "INVALID_ARGUMENT"},
		{"too large", "/v1/tools/domains.verify_dns:invoke", key, contentTypeJSON, `{"input":{"domain":"` + strings.Repeat("a", 100) + `"}}`, http.MethodPost, 413, "MESSAGE_TOO_LARGE"},
		{"unknown field", "/v1/tools/domains.verify_dns:invoke", key, contentTypeJSON, `{"args":{}}`, http.MethodPost, 400, "INVALID_ARGUMENT"},
		{"input not object", "/v1/tools/domains.verify_dns:invoke", key, contentTypeJSON, `{"input":[1]}`, http.MethodPost, 400, "INVALID_ARGUMENT"},
		{"trailing data", "/v1/tools/domains.verify_dns:invoke", key, contentTypeJSON, `{} {}`, http.MethodPost, 400, "INVALID_ARGUMENT"},
		{"wrong method", "/v1/tools/domains.verify_dns:invoke", key, contentTypeJSON, ``, http.MethodGet, 405, "INVALID_ARGUMENT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := send(t, env.client, tc.method, env.url+tc.path, tc.key, tc.ctype, tc.body)
			assert.Equal(t, tc.status, r.status, string(r.raw))
			assert.Equal(t, tc.reason, r.body["reason"])
			assert.InDelta(t, tc.status, r.body["status"], 0)
		})
	}
}

func TestAuthUnavailable(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *toolstest.Core) { c.AuthErr = reason.Errorf(reason.Unavailable, "") }, toolsrest.Config{})
	r := send(t, e.client, http.MethodGet, e.url+"/v1/tools", toolstest.NewKey(t, authn.KindLive), "", "")
	assert.Equal(t, http.StatusServiceUnavailable, r.status)
	assert.Equal(t, "1", r.header.Get("Retry-After"))
	assert.Equal(t, "UNAVAILABLE", r.body["reason"])
}
