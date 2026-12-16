package httpapi_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/platform/testnet"
)

type reqSpec struct {
	method, path, body string
	headers            map[string]string
	noAuth             bool
}

func do(t *testing.T, handler http.Handler, s reqSpec) *httptest.ResponseRecorder {
	t.Helper()
	var body io.Reader
	if s.body != "" {
		body = strings.NewReader(s.body)
	}
	r := httptest.NewRequestWithContext(t.Context(), s.method, s.path, body)
	if !s.noAuth {
		r.Header.Set("Authorization", "Bearer "+testKey)
	}
	for k, v := range s.headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func decode(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &m), w.Body.String())
	return m
}

var idem = map[string]string{"Idempotency-Key": "k-1"}

func TestHappyPaths(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		spec   reqSpec
		status int
		method string // expected core RPC
		check  func(t *testing.T, m map[string]any, f *fakeCore)
	}{
		{
			name: "send", status: 202, method: "SendMessage",
			spec: reqSpec{method: "POST", path: "/v1/send/transactional", headers: idem, body: `{"from":"a@example.com","to":["ok@example.org","bad@example.org"],"cc":["c@example.org"],"subject":"hi","text":"t","html":"<p>t</p>","headers":{"X-B":"2","X-A":"1"},"tags":["x"]}`},
			check: func(t *testing.T, m map[string]any, f *fakeCore) {
				t.Helper()
				assert.Equal(t, "msg_1", m["message_id"])
				assert.Equal(t, "queued", m["status"])
				assert.Equal(t, []any{"ok@example.org"}, m["accepted"])
				assert.Equal(t, []any{
					map[string]any{"email": "bad@example.org", "reason": "SUPPRESSED"},
					map[string]any{"email": "rej@example.org", "reason": "rejected"},
				}, m["rejected"])
				req := f.last().msg.(*corev1.SendMessageRequest)
				assert.Equal(t, "k-1", req.GetIdempotencyKey())
				assert.Equal(t, corev1.Stream_STREAM_TRANSACTIONAL, req.GetStream())
				require.Len(t, req.GetHeaders(), 2)
				assert.Equal(t, "X-A", req.GetHeaders()[0].GetName())
				assert.Equal(t, []string{"c@example.org"}, req.GetCc())
			},
		},
		{
			name: "get message", status: 200, method: "GetMessage",
			spec: reqSpec{method: "GET", path: "/v1/messages/msg_9"},
			check: func(t *testing.T, m map[string]any, _ *fakeCore) {
				t.Helper()
				assert.Equal(t, "msg_9", m["id"])
				assert.Equal(t, "transactional", m["stream"])
				assert.Equal(t, []any{}, m["tags"])
				rs := m["recipients"].([]any)
				require.Len(t, rs, 2)
				first := rs[0].(map[string]any)
				assert.Equal(t, "to", first["type"])
				assert.Equal(t, "delivered", first["status"])
				assert.InDelta(t, 250, first["last_smtp_code"], 0)
				assert.Equal(t, "2026-01-02T03:04:05Z", first["last_event_at"])
				second := rs[1].(map[string]any)
				assert.Nil(t, second["last_smtp_code"])
				assert.Nil(t, second["last_event_at"])
			},
		},
		{
			name: "message events", status: 200, method: "ListMessageEvents",
			spec: reqSpec{method: "GET", path: "/v1/messages/msg_1/events?limit=7&cursor=abc"},
			check: func(t *testing.T, m map[string]any, f *fakeCore) {
				t.Helper()
				req := f.last().msg.(*corev1.ListMessageEventsRequest)
				assert.Equal(t, int32(7), req.GetPage().GetPageSize())
				assert.Equal(t, "abc", req.GetPage().GetPageToken())
				assert.Nil(t, m["next_cursor"])
				ev := m["data"].([]any)[0].(map[string]any)
				assert.Equal(t, "delivered", ev["type"])
				assert.InDelta(t, 250, ev["smtp_code"], 0)
				assert.Equal(t, "2026-01-02T03:04:05Z", ev["occurred_at"])
				assert.Nil(t, m["data"].([]any)[1].(map[string]any)["smtp_code"])
			},
		},
		{
			name: "create domain", status: 201, method: "CreateDomain",
			spec: reqSpec{method: "POST", path: "/v1/domains", headers: idem, body: `{"name":"example.com"}`},
			check: func(t *testing.T, m map[string]any, _ *fakeCore) {
				t.Helper()
				assert.Equal(t, "dom_1", m["id"])
				assert.Equal(t, "degraded_dns", m["status"])
				assert.Nil(t, m["verified_at"])
				assert.Len(t, m["records"], 1)
			},
		},
		{
			name: "open domain dispute", status: 201, method: "OpenDomainDispute",
			spec: reqSpec{method: "POST", path: "/v1/domain-disputes", body: `{"name":"example.com","contact":"dns admin, ada@example.com"}`},
			check: func(t *testing.T, m map[string]any, f *fakeCore) {
				t.Helper()
				req := f.last().msg.(*corev1.OpenDomainDisputeRequest)
				assert.Equal(t, "example.com", req.GetName())
				assert.Equal(t, "dns admin, ada@example.com", req.GetContact())
				assert.Equal(t, "dsp_1", m["id"])
				assert.Equal(t, "open", m["status"])
				assert.Nil(t, m["resolved_at"])
				assert.Equal(t, "s._domainkey.example.com", m["record"].(map[string]any)["name"])
			},
		},
		{
			name: "list domains", status: 200, method: "ListDomains",
			spec: reqSpec{method: "GET", path: "/v1/domains"},
			check: func(t *testing.T, m map[string]any, f *fakeCore) {
				t.Helper()
				assert.Equal(t, int32(50), f.last().msg.(*corev1.ListDomainsRequest).GetPage().GetPageSize())
				assert.Len(t, m["data"], 1)
				assert.Equal(t, "tok2", m["next_cursor"])
			},
		},
		{
			name: "get domain", status: 200, method: "GetDomain",
			spec: reqSpec{method: "GET", path: "/v1/domains/dom_1"},
			check: func(t *testing.T, m map[string]any, _ *fakeCore) {
				t.Helper()
				assert.Equal(t, "example.com", m["name"])
			},
		},
		{
			name: "dns plan", status: 200, method: "GetDNSPlan",
			spec: reqSpec{method: "GET", path: "/v1/domains/dom_1/dns-plan"},
			check: func(t *testing.T, m map[string]any, _ *fakeCore) {
				t.Helper()
				rec := m["records"].([]any)[0].(map[string]any)
				assert.Equal(t, "dkim", rec["purpose"])
				assert.Equal(t, "CNAME", rec["type"])
				assert.Equal(t, true, rec["required"])
				assert.InDelta(t, 300, rec["ttl"], 0)
			},
		},
		{
			name: "verify", status: 200, method: "VerifyDomain",
			spec: reqSpec{method: "POST", path: "/v1/domains/dom_1/verify", headers: idem},
			check: func(t *testing.T, m map[string]any, f *fakeCore) {
				t.Helper()
				assert.Equal(t, "k-1", f.last().msg.(*corev1.VerifyDomainRequest).GetIdempotencyKey())
				checks := m["checks"].([]any)
				require.Len(t, checks, 2)
				c := checks[0].(map[string]any)
				assert.Equal(t, "mismatch", c["status"])
				assert.Equal(t, []any{"x"}, c["observed"])
				assert.Equal(t, []any{}, checks[1].(map[string]any)["observed"])
				assert.NotNil(t, m["domain"])
			},
		},
		{
			name: "verify without idempotency key", status: 200, method: "VerifyDomain",
			spec: reqSpec{method: "POST", path: "/v1/domains/dom_1/verify"},
		},
		{
			name: "rotate dkim", status: 202, method: "RotateDKIM",
			spec: reqSpec{method: "POST", path: "/v1/domains/dom_1/dkim/rotate", headers: idem},
			check: func(t *testing.T, body map[string]any, f *fakeCore) {
				t.Helper()
				req := f.last().msg.(*corev1.RotateDKIMRequest)
				assert.Equal(t, "dom_1", req.GetDomainId())
				assert.Equal(t, "k-1", req.GetIdempotencyKey())
				assert.Equal(t, "dom_1", body["domain"].(map[string]any)["id"])
				keys := body["dkim_keys"].([]any)
				require.Len(t, keys, 2)
				active, pending := keys[0].(map[string]any), keys[1].(map[string]any)
				assert.Equal(t, "active", active["status"])
				assert.Equal(t, "c202601", active["selector"])
				assert.Equal(t, "rsa-sha256", active["algorithm"])
				assert.Equal(t, "2026-01-02T03:04:05Z", active["activated_at"])
				assert.Equal(t, "pending", pending["status"])
				assert.Nil(t, pending["activated_at"])
				assert.Nil(t, pending["retired_at"])
				assert.Len(t, body["records"], 1)
				assert.NotContains(t, body, "private_key", "no key material")
			},
		},
		{
			name: "list suppressions filters stream", status: 200, method: "ListSuppressions",
			spec: reqSpec{method: "GET", path: "/v1/suppressions?stream=marketing&reason=hard_bounce"},
			check: func(t *testing.T, m map[string]any, f *fakeCore) {
				t.Helper()
				assert.Equal(t, corev1.SuppressionReason_SUPPRESSION_REASON_HARD_BOUNCE, f.last().msg.(*corev1.ListSuppressionsRequest).GetReason())
				data := m["data"].([]any)
				require.Len(t, data, 1)
				s := data[0].(map[string]any)
				assert.Equal(t, "marketing", s["stream"])
				assert.Equal(t, "hard_bounce", s["reason"])
			},
		},
		{
			name: "list suppressions by email", status: 200, method: "CheckSuppression",
			spec: reqSpec{method: "GET", path: "/v1/suppressions?email=a@example.org"},
			check: func(t *testing.T, m map[string]any, _ *fakeCore) {
				t.Helper()
				assert.Empty(t, m["data"]) // fake reports not suppressed
			},
		},
		{
			name: "add suppression", status: 201, method: "AddSuppression",
			spec: reqSpec{method: "POST", path: "/v1/suppressions", headers: idem, body: `{"email":"a@example.org","stream":"marketing","reason":"complaint"}`},
			check: func(t *testing.T, m map[string]any, f *fakeCore) {
				t.Helper()
				req := f.last().msg.(*corev1.AddSuppressionRequest)
				assert.Equal(t, corev1.SuppressionReason_SUPPRESSION_REASON_COMPLAINT, req.GetReason())
				assert.Equal(t, corev1.Stream_STREAM_MARKETING, req.GetStream())
				assert.Equal(t, "sup_1", m["id"])
			},
		},
		{
			name: "add suppression defaults to manual", status: 201, method: "AddSuppression",
			spec: reqSpec{method: "POST", path: "/v1/suppressions", headers: idem, body: `{"email":"a@example.org"}`},
			check: func(t *testing.T, _ map[string]any, f *fakeCore) {
				t.Helper()
				assert.Equal(t, corev1.SuppressionReason_SUPPRESSION_REASON_MANUAL, f.last().msg.(*corev1.AddSuppressionRequest).GetReason())
			},
		},
		{
			name: "remove suppression", status: 204, method: "RemoveSuppression",
			spec: reqSpec{method: "DELETE", path: "/v1/suppressions/a%40example.org?stream=transactional"},
			check: func(t *testing.T, _ map[string]any, f *fakeCore) {
				t.Helper()
				req := f.last().msg.(*corev1.RemoveSuppressionRequest)
				assert.Equal(t, "a@example.org", req.GetEmail())
				assert.Equal(t, corev1.Stream_STREAM_TRANSACTIONAL, req.GetStream())
			},
		},
		{
			name: "check suppression", status: 200, method: "CheckSuppression",
			spec: reqSpec{method: "GET", path: "/v1/suppressions/check?email=a@example.org&stream=marketing"},
			check: func(t *testing.T, m map[string]any, _ *fakeCore) {
				t.Helper()
				assert.Equal(t, false, m["suppressed"])
				assert.Nil(t, m["reason"])
				assert.Nil(t, m["since"])
			},
		},
		{
			name: "create credential", status: 201, method: "CreateCredential",
			spec: reqSpec{method: "POST", path: "/v1/credentials", headers: idem, body: `{"name":"ci","kind":"live","scopes":["send:tx"],"domain_id":"dom_1","allowed_from":"a@example.com"}`},
			check: func(t *testing.T, m map[string]any, f *fakeCore) {
				t.Helper()
				req := f.last().msg.(*corev1.CreateCredentialRequest)
				assert.Equal(t, corev1.CredentialKind_CREDENTIAL_KIND_LIVE, req.GetKind())
				assert.Equal(t, "dom_1", req.GetDomainId())
				assert.Equal(t, testKey, m["secret"])
				c := m["credential"].(map[string]any)
				assert.Equal(t, "concord_live_abcdefghijkl", c["key_prefix"])
				assert.Nil(t, c["domain_id"])
				assert.Nil(t, c["revoked_at"])
			},
		},
		{
			name: "list credentials", status: 200, method: "ListCredentials",
			spec: reqSpec{method: "GET", path: "/v1/credentials?include_revoked=true"},
			check: func(t *testing.T, _ map[string]any, f *fakeCore) {
				t.Helper()
				assert.True(t, f.last().msg.(*corev1.ListCredentialsRequest).GetIncludeRevoked())
			},
		},
		{
			name: "revoke credential", status: 200, method: "RevokeCredential",
			spec: reqSpec{method: "DELETE", path: "/v1/credentials/cred_1"},
			check: func(t *testing.T, m map[string]any, _ *fakeCore) {
				t.Helper()
				assert.Equal(t, "2026-01-02T03:04:05Z", m["revoked_at"])
			},
		},
		{
			name: "create webhook", status: 201, method: "CreateWebhookEndpoint",
			spec: reqSpec{method: "POST", path: "/v1/webhooks", headers: idem, body: `{"url":"https://hooks.example.com/concord","events":["email.delivered"]}`},
			check: func(t *testing.T, m map[string]any, f *fakeCore) {
				t.Helper()
				req := f.last().msg.(*corev1.CreateWebhookEndpointRequest)
				assert.Equal(t, "https://hooks.example.com/concord", req.GetUrl())
				assert.Equal(t, []string{"email.delivered"}, req.GetEvents())
				assert.Equal(t, "k-1", req.GetIdempotencyKey())
				assert.Equal(t, "whsec_test", m["signing_secret"])
				e := m["endpoint"].(map[string]any)
				assert.Equal(t, "whk_1", e["id"])
				assert.Equal(t, true, e["active"])
				assert.Nil(t, e["disabled_reason"])
				assert.Nil(t, e["failing_since"])
				assert.Equal(t, "2026-01-02T03:04:05Z", e["created_at"])
			},
		},
		{
			name: "list webhooks", status: 200, method: "ListWebhookEndpoints",
			spec: reqSpec{method: "GET", path: "/v1/webhooks?limit=5&cursor=c1"},
			check: func(t *testing.T, m map[string]any, f *fakeCore) {
				t.Helper()
				req := f.last().msg.(*corev1.ListWebhookEndpointsRequest)
				assert.Equal(t, int32(5), req.GetPage().GetPageSize())
				assert.Equal(t, "c1", req.GetPage().GetPageToken())
				data := m["data"].([]any)
				require.Len(t, data, 2)
				assert.Equal(t, []any{}, data[1].(map[string]any)["events"])
			},
		},
		{
			name: "delete webhook", status: 204, method: "DeleteWebhookEndpoint",
			spec: reqSpec{method: "DELETE", path: "/v1/webhooks/whk_1", headers: idem},
			check: func(t *testing.T, _ map[string]any, f *fakeCore) {
				t.Helper()
				req := f.last().msg.(*corev1.DeleteWebhookEndpointRequest)
				assert.Equal(t, "whk_1", req.GetEndpointId())
				assert.Equal(t, "k-1", req.GetIdempotencyKey())
			},
		},
		{
			name: "list webhook deliveries", status: 200, method: "ListWebhookDeliveries",
			spec: reqSpec{method: "GET", path: "/v1/webhooks/whk_1/deliveries"},
			check: func(t *testing.T, m map[string]any, f *fakeCore) {
				t.Helper()
				assert.Equal(t, "whk_1", f.last().msg.(*corev1.ListWebhookDeliveriesRequest).GetEndpointId())
				data := m["data"].([]any)
				require.Len(t, data, 2)
				d := data[0].(map[string]any)
				assert.Equal(t, "retrying", d["status"])
				assert.InDelta(t, 503, d["last_http_code"], 0)
				assert.InDelta(t, 2, d["attempts"], 0)
				assert.Equal(t, "2026-01-02T03:04:05Z", d["next_retry_at"])
				d = data[1].(map[string]any)
				assert.Equal(t, "delivered", d["status"])
				assert.Nil(t, d["last_http_code"])
				assert.Nil(t, d["next_retry_at"])
			},
		},
		{
			name: "replay webhook delivery", status: 202, method: "ReplayWebhookDelivery",
			spec: reqSpec{method: "POST", path: "/v1/webhooks/deliveries/whd_1/replay", headers: idem},
			check: func(t *testing.T, m map[string]any, f *fakeCore) {
				t.Helper()
				req := f.last().msg.(*corev1.ReplayWebhookDeliveryRequest)
				assert.Equal(t, "whd_1", req.GetDeliveryId())
				assert.Equal(t, "k-1", req.GetIdempotencyKey())
				assert.Equal(t, "whd_3", m["id"])
				assert.Equal(t, "pending", m["status"])
				assert.Equal(t, "evt_1", m["event_id"])
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			api, core := newAPI(t, nil)
			core.next = "tok2"
			if tt.name == "list domains" {
				core.next = "tok2"
			} else if tt.method != "ListDomains" {
				core.next = ""
			}
			recorder := do(t, api, tt.spec)
			require.Equal(t, tt.status, recorder.Code, recorder.Body.String())
			assert.Equal(t, tt.method, core.last().method)
			assert.NotEmpty(t, recorder.Header().Get("X-Request-Id"))
			assert.Equal(t, "nosniff", recorder.Header().Get("X-Content-Type-Options"))
			assert.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
			if tt.status != 204 {
				assert.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
			}
			if tt.check != nil {
				var m map[string]any
				if recorder.Body.Len() > 0 {
					m = decode(t, recorder)
				}
				tt.check(t, m, core)
			}
		})
	}
}

func TestSuppressionEmailLookupFindsEntry(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, nil)
	f.suppressed = true
	w := do(t, api, reqSpec{method: "GET", path: "/v1/suppressions?email=a@example.org"})
	require.Equal(t, 200, w.Code)
	assert.Len(t, decode(t, w)["data"], 1)

	w = do(t, api, reqSpec{method: "GET", path: "/v1/suppressions/check?email=a@example.org"})
	m := decode(t, w)
	assert.Equal(t, true, m["suppressed"])
	assert.Equal(t, "hard_bounce", m["reason"])
	assert.Equal(t, "2026-01-02T03:04:05Z", m["since"])
}

func TestAuthorizationForwarding(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, nil)
	w := do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1", headers: map[string]string{"Authorization": "bearer   x"}})
	require.Equal(t, 401, w.Code)

	w = do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1", headers: map[string]string{"X-Request-Id": "req-abc_123"}})
	require.Equal(t, 200, w.Code)
	got := f.last()
	assert.Equal(t, "Bearer "+testKey, got.auth)
	assert.Equal(t, "req-abc_123", got.reqID)
	assert.Equal(t, "req-abc_123", w.Header().Get("X-Request-Id"))
}

func TestMissingAuthorizationNeverCallsCore(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	for _, r := range api.Routes() {
		method, path, _ := strings.Cut(r, " ")
		if path == "/v1/openapi.json" {
			continue
		}
		path = strings.NewReplacer("{id}", "x", "{email}", "a@example.org").Replace(path)
		w := do(t, api, reqSpec{method: method, path: path, noAuth: true, headers: idem, body: `{}`})
		require.Equal(t, 401, w.Code, r)
		p := decode(t, w)
		assert.Equal(t, "UNAUTHENTICATED", p["reason"], r)
		assert.Equal(t, `Bearer realm="concord"`, w.Header().Get("WWW-Authenticate"))
	}
	assert.Zero(t, core.callCount())
}

func TestRequestIDGeneratedWhenInvalid(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, nil)
	w := do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1", headers: map[string]string{"X-Request-Id": "bad id\twith space"}})
	id := w.Header().Get("X-Request-Id")
	assert.True(t, strings.HasPrefix(id, "req_"), id)
	assert.Equal(t, id, f.last().reqID)

	f.setFail(reason.Errorf(reason.NotFound, "nope"))
	w = do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1"})
	assert.Equal(t, w.Header().Get("X-Request-Id"), decode(t, w)["request_id"])
}

func TestMissingIdempotencyKey(t *testing.T) {
	t.Parallel()
	posts := []reqSpec{
		{method: "POST", path: "/v1/send/transactional", body: `{"from":"a@example.com","to":["b@example.org"]}`},
		{method: "POST", path: "/v1/domains", body: `{"name":"example.com"}`},
		{method: "POST", path: "/v1/suppressions", body: `{"email":"a@example.org"}`},
		{method: "POST", path: "/v1/credentials", body: `{"name":"n","kind":"live","scopes":["s"]}`},
		{method: "POST", path: "/v1/webhooks", body: `{"url":"https://hooks.example.com","events":["email.sent"]}`},
		{method: "POST", path: "/v1/webhooks/deliveries/whd_1/replay"},
	}
	for _, spec := range posts {
		t.Run(spec.path, func(t *testing.T) {
			t.Parallel()
			api, f := newAPI(t, nil)
			w := do(t, api, spec)
			require.Equal(t, 400, w.Code)
			p := decode(t, w)
			assert.Equal(t, "INVALID_ARGUMENT", p["reason"])
			assert.Equal(t, "Idempotency-Key", p["field"])
			assert.Zero(t, f.callCount())

			spec.headers = map[string]string{"Idempotency-Key": "bad key"}
			assert.Equal(t, 400, do(t, api, spec).Code)
			spec.headers = map[string]string{"Idempotency-Key": strings.Repeat("a", 256)}
			assert.Equal(t, 400, do(t, api, spec).Code)
		})
	}
}

func TestValidationErrors(t *testing.T) {
	t.Parallel()
	send := func(body string) reqSpec {
		return reqSpec{method: "POST", path: "/v1/send/transactional", headers: idem, body: body}
	}
	many := `"` + strings.Repeat(`a@example.org","`, 51) + `z@example.org"`
	tests := []struct {
		name  string
		spec  reqSpec
		field string
	}{
		{"send no from", send(`{"to":["a@example.org"]}`), "from"},
		{"send no recipients", send(`{"from":"a@example.com"}`), "to"},
		{"send too many recipients", send(`{"from":"a@example.com","to":[` + many + `]}`), "to"},
		{"send long subject", send(`{"from":"a@example.com","to":["a@example.org"],"subject":"` + strings.Repeat("x", 999) + `"}`), "subject"},
		{"send many tags", send(`{"from":"a@example.com","to":["a@example.org"],"tags":["1","2","3","4","5","6","7","8","9","10","11","12","13","14","15","16","17","18","19","20","21"]}`), "tags"},
		{"send many headers", send(`{"from":"a@example.com","to":["a@example.org"],"headers":{` + manyHeaders(51) + `}}`), "headers"},
		{"header reserved", send(`{"from":"a@example.com","to":["a@example.org"],"headers":{"Bcc":"x@example.org"}}`), "headers"},
		{"header bad name", send(`{"from":"a@example.com","to":["a@example.org"],"headers":{"X Bad:":"1"}}`), "headers"},
		{"header crlf value", send(`{"from":"a@example.com","to":["a@example.org"],"headers":{"X-A":"1\r\nBcc: x"}}`), "headers"},
		{"unknown field", send(`{"from":"a@example.com","to":["a@example.org"],"bogus":1}`), ""},
		{"wrong type", send(`{"from":5}`), ""},
		{"two objects", send(`{"from":"a"}{"from":"b"}`), ""},
		{"empty body", send(``), ""},
		{"not json", send(`nope`), ""},
		{"domain empty", reqSpec{method: "POST", path: "/v1/domains", headers: idem, body: `{"name":""}`}, "name"},
		{"suppression bad email", reqSpec{method: "POST", path: "/v1/suppressions", headers: idem, body: `{"email":"nope"}`}, "email"},
		{"suppression bad stream", reqSpec{method: "POST", path: "/v1/suppressions", headers: idem, body: `{"email":"a@b.co","stream":"x"}`}, "stream"},
		{"suppression bad reason", reqSpec{method: "POST", path: "/v1/suppressions", headers: idem, body: `{"email":"a@b.co","reason":"unspecified"}`}, "reason"},
		{"credential no name", reqSpec{method: "POST", path: "/v1/credentials", headers: idem, body: `{"kind":"live","scopes":["s"]}`}, "name"},
		{"credential bad kind", reqSpec{method: "POST", path: "/v1/credentials", headers: idem, body: `{"name":"n","kind":"root","scopes":["s"]}`}, "kind"},
		{"credential no scopes", reqSpec{method: "POST", path: "/v1/credentials", headers: idem, body: `{"name":"n","kind":"live"}`}, "scopes"},
		{"credential empty scope", reqSpec{method: "POST", path: "/v1/credentials", headers: idem, body: `{"name":"n","kind":"live","scopes":[""]}`}, "scopes"},
		{"credential bad domain", reqSpec{method: "POST", path: "/v1/credentials", headers: idem, body: `{"name":"n","kind":"live","scopes":["s"],"domain_id":"a b"}`}, "domain_id"},
		{"credential bad allowed_from", reqSpec{method: "POST", path: "/v1/credentials", headers: idem, body: `{"name":"n","kind":"live","scopes":["s"],"allowed_from":"a\nb"}`}, "allowed_from"},
		{"limit zero", reqSpec{method: "GET", path: "/v1/domains?limit=0"}, "limit"},
		{"limit large", reqSpec{method: "GET", path: "/v1/domains?limit=101"}, "limit"},
		{"limit text", reqSpec{method: "GET", path: "/v1/messages/m/events?limit=x"}, "limit"},
		{"cursor long", reqSpec{method: "GET", path: "/v1/credentials?cursor=" + strings.Repeat("a", 1025)}, "cursor"},
		{"include_revoked bad", reqSpec{method: "GET", path: "/v1/credentials?include_revoked=maybe"}, "include_revoked"},
		{"check no email", reqSpec{method: "GET", path: "/v1/suppressions/check"}, "email"},
		{"check bad stream", reqSpec{method: "GET", path: "/v1/suppressions/check?email=a@b.co&stream=zz"}, "stream"},
		{"list bad email", reqSpec{method: "GET", path: "/v1/suppressions?email=zz"}, "email"},
		{"list bad reason", reqSpec{method: "GET", path: "/v1/suppressions?reason=zz"}, "reason"},
		{"list bad stream", reqSpec{method: "GET", path: "/v1/suppressions?stream=zz"}, "stream"},
		{"remove bad email", reqSpec{method: "DELETE", path: "/v1/suppressions/nope"}, "email"},
		{"remove bad stream", reqSpec{method: "DELETE", path: "/v1/suppressions/a@b.co?stream=zz"}, "stream"},
		{"id too long", reqSpec{method: "GET", path: "/v1/domains/" + strings.Repeat("a", 129)}, "id"},
		{"webhook no url", reqSpec{method: "POST", path: "/v1/webhooks", headers: idem, body: `{"events":["email.sent"]}`}, "url"},
		{"webhook long url", reqSpec{method: "POST", path: "/v1/webhooks", headers: idem, body: `{"url":"https://a.example/` + strings.Repeat("a", 2048) + `","events":["email.sent"]}`}, "url"},
		{"webhook url with space", reqSpec{method: "POST", path: "/v1/webhooks", headers: idem, body: `{"url":"https://a.example/a b","events":["email.sent"]}`}, "url"},
		{"webhook no events", reqSpec{method: "POST", path: "/v1/webhooks", headers: idem, body: `{"url":"https://a.example"}`}, "events"},
		{"webhook empty event", reqSpec{method: "POST", path: "/v1/webhooks", headers: idem, body: `{"url":"https://a.example","events":[""]}`}, "events"},
		{"webhook deliveries bad id", reqSpec{method: "GET", path: "/v1/webhooks/" + strings.Repeat("a", 129) + "/deliveries"}, "id"},
		{"webhook deliveries bad limit", reqSpec{method: "GET", path: "/v1/webhooks/whk_1/deliveries?limit=0"}, "limit"},
		{"webhook delete bad id", reqSpec{method: "DELETE", path: "/v1/webhooks/" + strings.Repeat("a", 129)}, "id"},
		{"webhook replay bad id", reqSpec{method: "POST", path: "/v1/webhooks/deliveries/" + strings.Repeat("a", 129) + "/replay", headers: idem}, "id"},
		{"webhooks bad cursor", reqSpec{method: "GET", path: "/v1/webhooks?cursor=" + strings.Repeat("a", 1025)}, "cursor"},
		{"webhook bad idempotency on delete", reqSpec{method: "DELETE", path: "/v1/webhooks/whk_1", headers: map[string]string{"Idempotency-Key": "a b"}}, "Idempotency-Key"},
		{"bad idempotency on delete", reqSpec{method: "DELETE", path: "/v1/credentials/c", headers: map[string]string{"Idempotency-Key": "a b"}}, "Idempotency-Key"},
		{"dispute without name", reqSpec{method: "POST", path: "/v1/domain-disputes", body: `{"contact":"x"}`}, "name"},
		{"dispute with a long name", reqSpec{method: "POST", path: "/v1/domain-disputes", body: `{"name":"` + strings.Repeat("a", 254) + `","contact":"x"}`}, "name"},
		{"dispute without contact", reqSpec{method: "POST", path: "/v1/domain-disputes", body: `{"name":"example.com","contact":"  "}`}, "contact"},
		{"dispute with a long contact", reqSpec{method: "POST", path: "/v1/domain-disputes", body: `{"name":"example.com","contact":"` + strings.Repeat("a", 1001) + `"}`}, "contact"},
		{"rotate dkim without idempotency key", reqSpec{method: "POST", path: "/v1/domains/dom_1/dkim/rotate"}, "Idempotency-Key"},
		{"rotate dkim bad id", reqSpec{method: "POST", path: "/v1/domains/" + strings.Repeat("a", 129) + "/dkim/rotate", headers: idem}, "id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			api, core := newAPI(t, nil)
			w := do(t, api, tt.spec)
			require.Equal(t, 400, w.Code, w.Body.String())
			assert.Equal(t, "application/problem+json", w.Header().Get("Content-Type"))
			p := decode(t, w)
			assert.Equal(t, "INVALID_ARGUMENT", p["reason"])
			assert.Equal(t, "https://docs.concord.example/errors/invalid-argument", p["type"])
			assert.InDelta(t, 400, p["status"], 0)
			if tt.field != "" {
				assert.Equal(t, tt.field, p["field"])
			}
			assert.Zero(t, core.callCount())
		})
	}
}

func manyHeaders(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = `"X-H` + strings.Repeat("a", i) + `":"v"`
	}
	return strings.Join(parts, ",")
}

func TestBodyLimit(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, func(o *httpapi.Options) { o.MaxBodyBytes = 64 })
	body := `{"from":"a@example.com","to":["a@example.org"],"text":"` + strings.Repeat("x", 200) + `"}`
	w := do(t, api, reqSpec{method: "POST", path: "/v1/send/transactional", headers: idem, body: body})
	require.Equal(t, 413, w.Code)
	assert.Equal(t, "MESSAGE_TOO_LARGE", decode(t, w)["reason"])
	assert.Zero(t, f.callCount())

	// Trailing garbage after a small object that crosses the limit.
	body = `{"name":"example.com"}` + strings.Repeat(" ", 100) + `{}`
	w = do(t, api, reqSpec{method: "POST", path: "/v1/domains", headers: idem, body: body})
	assert.Equal(t, 413, w.Code)
}

func TestErrorMappingPerReason(t *testing.T) {
	t.Parallel()
	for _, info := range reason.All() {
		t.Run(string(info.Reason), func(t *testing.T) {
			t.Parallel()
			api, f := newAPI(t, nil)
			f.setFail(reason.NewError(info.Reason, "specific detail", map[string]string{"field": "to", "retry_after": "17"}))
			recorder := do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1"})
			require.Equal(t, info.HTTPStatus, recorder.Code)
			assert.Equal(t, "application/problem+json", recorder.Header().Get("Content-Type"))
			p := decode(t, recorder)
			assert.Equal(t, string(info.Reason), p["reason"])
			assert.Equal(t, "specific detail", p["detail"])
			assert.Equal(t, "to", p["field"])
			assert.NotEmpty(t, p["title"])
			if info.HTTPStatus == 429 || info.HTTPStatus == 503 {
				assert.Equal(t, "17", recorder.Header().Get("Retry-After"))
			} else {
				assert.Empty(t, recorder.Header().Get("Retry-After"))
			}
		})
	}
}

func TestRetryAfterDefaults(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, nil)
	f.setFail(reason.Errorf(reason.QuotaExceeded, ""))
	w := do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1"})
	assert.Equal(t, "60", w.Header().Get("Retry-After"))
	f.setFail(reason.NewError(reason.Unavailable, "", map[string]string{"retry_after": "junk"}))
	w = do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1"})
	assert.Equal(t, "5", w.Header().Get("Retry-After"))
	assert.Equal(t, reason.MustInfo(reason.Unavailable).Fix, decode(t, w)["detail"])
}

func TestForeignErrorsDoNotLeak(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, nil)
	f.setFail(connect.NewError(connect.CodeUnknown, errors.New("dial tcp 10.1.2.3:5432: secret-host")))
	w := do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1"})
	require.Equal(t, 500, w.Code)
	assert.NotContains(t, w.Body.String(), "secret-host")
	assert.Equal(t, "INTERNAL", decode(t, w)["reason"])
}

func TestCoreDownIsUnavailable(t *testing.T) {
	t.Parallel()
	url := testnet.DeadURL(t)
	api, err := httpapi.New(httpapi.Options{CoreURL: url})
	require.NoError(t, err)
	w := do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1"})
	require.Equal(t, 503, w.Code, w.Body.String())
	assert.NotEmpty(t, w.Header().Get("Retry-After"))
	assert.NotContains(t, w.Body.String(), "127.0.0.1")
}

func TestRoutingProblems(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, nil)
	w := do(t, api, reqSpec{method: "GET", path: "/v1/nope"})
	require.Equal(t, 404, w.Code)
	assert.Equal(t, "NOT_FOUND", decode(t, w)["reason"])

	w = do(t, api, reqSpec{method: "PUT", path: "/v1/domains"})
	require.Equal(t, 405, w.Code)
	assert.Contains(t, w.Header().Get("Allow"), "GET")
	assert.Equal(t, "application/problem+json", w.Header().Get("Content-Type"))
	assert.Zero(t, f.callCount())
}

func TestRateLimitHeadersAndRefill(t *testing.T) {
	t.Parallel()
	clk := &manualClock{t: fixedTime}
	api, _ := newAPI(t, func(o *httpapi.Options) {
		o.RateLimit = httpapi.RateLimit{Rate: 1, Burst: 2}
		o.Now = clk.Now
	})
	spec := reqSpec{method: "GET", path: "/v1/domains/dom_1"}
	recorder := do(t, api, spec)
	assert.Equal(t, 200, recorder.Code)
	assert.Equal(t, "2", recorder.Header().Get("RateLimit-Limit"))
	assert.Equal(t, "1", recorder.Header().Get("RateLimit-Remaining"))
	assert.Equal(t, "1", recorder.Header().Get("RateLimit-Reset"))
	recorder = do(t, api, spec)
	assert.Equal(t, "0", recorder.Header().Get("RateLimit-Remaining"))

	recorder = do(t, api, spec)
	require.Equal(t, 429, recorder.Code)
	assert.Equal(t, "RATE_LIMITED", decode(t, recorder)["reason"])
	assert.Equal(t, "1", recorder.Header().Get("Retry-After"))
	assert.Equal(t, "0", recorder.Header().Get("RateLimit-Remaining"))

	// A different key has its own bucket; the secret part is irrelevant.
	other := "concord_live_zzzzzzzzzzzz_abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwx"
	recorder = do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1", headers: map[string]string{"Authorization": "Bearer " + other}})
	assert.Equal(t, 200, recorder.Code)

	clk.advance(2)
	assert.Equal(t, 200, do(t, api, spec).Code)
}

func TestRateLimitForgedSecretDoesNotUseVictimBucket(t *testing.T) {
	t.Parallel()
	clk := &manualClock{t: fixedTime}
	api, _ := newAPI(t, func(o *httpapi.Options) {
		o.RateLimit = httpapi.RateLimit{Rate: 1, Burst: 2}
		o.Now = clk.Now
	})
	victim := reqSpec{method: "GET", path: "/v1/domains/dom_1"}
	forged := reqSpec{method: "GET", path: "/v1/domains/dom_1", headers: map[string]string{
		"Authorization": "Bearer " + strings.Replace(testKey, testKey[len(testKey)-4:], "ZZZZ", 1),
	}}
	do(t, api, forged)
	do(t, api, forged)
	assert.Equal(t, 429, do(t, api, forged).Code)
	assert.Equal(t, 200, do(t, api, victim).Code)
}

func TestRateLimitUnparseableKeyBucketsByAddress(t *testing.T) {
	t.Parallel()
	clk := &manualClock{t: fixedTime}
	api, f := newAPI(t, func(o *httpapi.Options) {
		o.RateLimit = httpapi.RateLimit{Rate: 1, Burst: 1}
		o.Now = clk.Now
	})
	bad := map[string]string{"Authorization": "Bearer not-a-concord-key"}
	r := reqSpec{method: "GET", path: "/v1/domains/dom_1", headers: bad}
	assert.Equal(t, 200, do(t, api, r).Code) // forwarded as-is; the core decides
	assert.Equal(t, "Bearer not-a-concord-key", f.last().auth)
	assert.Equal(t, 429, do(t, api, r).Code)
}

func TestOpenAPIServed(t *testing.T) {
	t.Parallel()
	api, _ := newAPI(t, nil)
	w := do(t, api, reqSpec{method: "GET", path: "/v1/openapi.json", noAuth: true})
	require.Equal(t, 200, w.Code)
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	m := decode(t, w)
	assert.Equal(t, "3.1.0", m["openapi"])
	assert.True(t, bytes.Equal(w.Body.Bytes(), httpapi.OpenAPI()))
}

func TestExtraMount(t *testing.T) {
	t.Parallel()
	var seen []string
	tools := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("X-Request-Id"))
		_, _ = io.WriteString(w, "tools:"+r.URL.Path)
	})
	api, core := newAPI(t, func(o *httpapi.Options) { o.Extra = map[string]http.Handler{httpapi.ToolsPrefix: tools} })
	for path, want := range map[string]string{"/v1/tools": "tools:/v1/tools", "/v1/tools/send:invoke": "tools:/v1/tools/send:invoke"} {
		w := do(t, api, reqSpec{method: "GET", path: path})
		assert.Equal(t, want, w.Body.String())
		assert.NotEmpty(t, w.Header().Get("X-Request-Id"))
		assert.NotEmpty(t, w.Header().Get("RateLimit-Limit"))
	}

	// The mount reads the validated request ID, never the client's header.
	seen = nil
	w := do(t, api, reqSpec{method: "GET", path: "/v1/tools", headers: map[string]string{"X-Request-Id": "bad\nid"}})
	require.Len(t, seen, 1)
	assert.True(t, strings.HasPrefix(seen[0], "req_"), seen[0])
	assert.Equal(t, w.Header().Get("X-Request-Id"), seen[0])
	assert.Zero(t, core.callCount())

	api, _ = newAPI(t, nil)
	assert.Equal(t, 404, do(t, api, reqSpec{method: "GET", path: "/v1/tools"}).Code)
}

func TestNewValidation(t *testing.T) {
	t.Parallel()
	for _, u := range []string{"", "core:8080", "ftp://core", "http://"} {
		_, err := httpapi.New(httpapi.Options{CoreURL: u})
		require.Error(t, err, u)
	}
	_, err := httpapi.New(httpapi.Options{CoreURL: "http://core:8080", Extra: map[string]http.Handler{"/other": http.NotFoundHandler()}})
	assert.Error(t, err)
}

func TestPanicRecovered(t *testing.T) {
	t.Parallel()
	boom := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("secret@example.org leaked?") })
	var logs bytes.Buffer
	api, _ := newAPI(t, func(o *httpapi.Options) {
		o.Extra = map[string]http.Handler{httpapi.ToolsPrefix: boom}
		o.Logger = newTestLogger(&logs)
	})
	w := do(t, api, reqSpec{method: "GET", path: "/v1/tools"})
	require.Equal(t, 500, w.Code)
	assert.Equal(t, "INTERNAL", decode(t, w)["reason"])
	assert.NotContains(t, logs.String(), "secret@example.org")
	assert.Contains(t, logs.String(), "handler panic")

	abort := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	api, _ = newAPI(t, func(o *httpapi.Options) { o.Extra = map[string]http.Handler{httpapi.ToolsPrefix: abort} })
	assert.PanicsWithValue(t, http.ErrAbortHandler, func() {
		do(t, api, reqSpec{method: "GET", path: "/v1/tools"})
	})
}

func TestAccessLogHasNoSensitiveData(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	api, _ := newAPI(t, func(o *httpapi.Options) { o.Logger = newTestLogger(&logs) })
	w := do(t, api, reqSpec{method: "DELETE", path: "/v1/suppressions/victim%40example.org?stream=marketing"})
	require.Equal(t, 204, w.Code)
	out := logs.String()
	assert.Contains(t, out, "DELETE /v1/suppressions/{email}")
	assert.Contains(t, out, `"status":204`)
	assert.NotContains(t, out, "victim")
	assert.NotContains(t, out, testKey)
	assert.NotContains(t, out, "abcdefghijkl")
}

func TestOpenAPIRoutesMatch(t *testing.T) {
	t.Parallel()
	api, _ := newAPI(t, func(o *httpapi.Options) {
		o.ConsoleToken, o.ConsoleOrigin = strings.Repeat("c", 32), "https://console.example.test"
		o.Webmail = &httpapi.WebmailOptions{
			StalwartURL: "http://stalwart.example.test", MasterUser: "webmail", MasterSecret: strings.Repeat("m", 16),
			PublicURL: "https://api.example.test",
		}
	})
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(httpapi.OpenAPI(), &doc))
	documented := map[string]bool{}
	for path, ops := range doc.Paths {
		if strings.HasPrefix(path, httpapi.ToolsPrefix) {
			continue // served by the tools package when mounted
		}
		for method := range ops {
			documented[strings.ToUpper(method)+" "+path] = true
		}
	}
	registered := map[string]bool{}
	for _, r := range api.Routes() {
		registered[r] = true
	}
	for r := range registered {
		assert.True(t, documented[r], "registered but undocumented: %s", r)
	}
	for r := range documented {
		assert.True(t, registered[r], "documented but not registered: %s", r)
	}
	assert.Contains(t, doc.Paths, "/v1/tools")
	assert.Contains(t, doc.Paths, "/v1/tools/{name}:invoke")
}

func TestOpenAPIRefsResolve(t *testing.T) {
	t.Parallel()
	var root any
	require.NoError(t, json.Unmarshal(httpapi.OpenAPI(), &root))
	var walk func(v any)
	walk = func(v any) {
		switch node := v.(type) {
		case map[string]any:
			if ref, ok := node["$ref"].(string); ok {
				cur := root
				for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
					m, ok := cur.(map[string]any)
					require.True(t, ok, ref)
					cur, ok = m[part]
					require.True(t, ok, "unresolved %s", ref)
				}
			}
			for _, c := range node {
				walk(c)
			}
		case []any:
			for _, c := range node {
				walk(c)
			}
		}
	}
	walk(root)
}
