package httpapi_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const restCanary = "canary-provider-credential"

func TestDNSProviderEndpoints(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, nil)

	w := do(t, api, reqSpec{method: "GET", path: "/v1/dns-providers"})
	require.Equal(t, 200, w.Code, w.Body.String())
	data := decode(t, w)["data"].([]any)
	require.Len(t, data, 1)
	p := data[0].(map[string]any)
	assert.Equal(t, "cloudflare", p["name"])
	assert.Equal(t, "api_token", p["fields"].([]any)[0].(map[string]any)["name"])

	w = do(t, api, reqSpec{
		method: "POST", path: "/v1/domains/dom_1/dns-connection", headers: idem,
		body: `{"provider":"cloudflare","zone":" example.com ","credentials":{"api_token":"` + restCanary + `"}}`,
	})
	require.Equal(t, 201, w.Code, w.Body.String())
	req := f.last().msg.(*corev1.ConnectDNSProviderRequest)
	assert.Equal(t, "dom_1", req.GetDomainId())
	assert.Equal(t, "example.com", req.GetZone())
	assert.Equal(t, "k-1", req.GetIdempotencyKey())
	assert.Equal(t, map[string]string{"api_token": restCanary}, req.GetCredentials())
	assert.NotContains(t, w.Body.String(), restCanary, "credentials are write-only")
	m := decode(t, w)
	assert.Equal(t, "active", m["status"])
	assert.Nil(t, m["last_error"])
	assert.NotContains(t, m, "credentials")

	w = do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1/dns-connection"})
	require.Equal(t, 200, w.Code)
	m = decode(t, w)
	assert.Equal(t, "failing", m["status"])
	assert.Equal(t, "rate_limited", m["last_error"])
	assert.Nil(t, m["last_applied_at"])

	f.next = "c2"
	w = do(t, api, reqSpec{method: "GET", path: "/v1/dns-connections?limit=3&cursor=c1"})
	require.Equal(t, 200, w.Code)
	lr := f.last().msg.(*corev1.ListDNSProviderConnectionsRequest)
	assert.Equal(t, int32(3), lr.GetPage().GetPageSize())
	assert.Equal(t, "c2", decode(t, w)["next_cursor"])

	w = do(t, api, reqSpec{method: "POST", path: "/v1/domains/dom_1/dns-connection/apply", body: `{"dry_run":true}`})
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.True(t, f.last().msg.(*corev1.ApplyDNSPlanRequest).GetDryRun())
	m = decode(t, w)
	assert.Equal(t, true, m["dry_run"])
	changes := m["changes"].([]any)
	require.Len(t, changes, 2)
	assert.Equal(t, "update", changes[0].(map[string]any)["action"])
	assert.Equal(t, []any{"v=spf1 mx -all"}, changes[0].(map[string]any)["previous"])
	assert.Nil(t, changes[0].(map[string]any)["reason"])
	assert.Equal(t, "conflict", changes[1].(map[string]any)["action"])
	assert.Equal(t, "spf_multiple", changes[1].(map[string]any)["reason"])
	assert.Equal(t, []any{}, changes[1].(map[string]any)["previous"])
	assert.Equal(t, []any{}, m["checks"])
	assert.Equal(t, "2026-01-02T03:04:05Z", m["connection"].(map[string]any)["last_applied_at"])

	w = do(t, api, reqSpec{method: "POST", path: "/v1/domains/dom_1/dns-connection/apply", headers: idem})
	require.Equal(t, 200, w.Code, "the body is optional")
	ar := f.last().msg.(*corev1.ApplyDNSPlanRequest)
	assert.False(t, ar.GetDryRun())
	assert.Equal(t, "k-1", ar.GetIdempotencyKey())

	w = do(t, api, reqSpec{method: "DELETE", path: "/v1/domains/dom_1/dns-connection", headers: idem})
	require.Equal(t, 204, w.Code)
	assert.Equal(t, "dom_1", f.last().msg.(*corev1.DeleteDNSProviderConnectionRequest).GetDomainId())
}

func TestConnectDNSProviderValidation(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 1025)
	cases := map[string]struct {
		body, field string
		headers     map[string]string
	}{
		"no idempotency key": {`{"provider":"cloudflare","credentials":{"api_token":"t"}}`, "Idempotency-Key", map[string]string{}},
		"no provider":        {`{"credentials":{"api_token":"t"}}`, "provider", idem},
		"long provider":      {`{"provider":"` + strings.Repeat("p", 33) + `","credentials":{"api_token":"t"}}`, "provider", idem},
		"bad zone":           {`{"provider":"cloudflare","zone":"ex\u0001ample.com","credentials":{"api_token":"t"}}`, "zone", idem},
		"no credentials":     {`{"provider":"cloudflare"}`, "credentials", idem},
		"empty field name":   {`{"provider":"cloudflare","credentials":{"":"t"}}`, "credentials", idem},
		"empty value":        {`{"provider":"cloudflare","credentials":{"api_token":""}}`, "credentials", idem},
		"long value":         {`{"provider":"cloudflare","credentials":{"api_token":"` + restCanary + long + `"}}`, "credentials", idem},
		"too many fields": {
			`{"provider":"cloudflare","credentials":{"a":"1","b":"1","c":"1","d":"1","e":"1","f":"1","g":"1","h":"1","i":"1"}}`, "credentials", idem,
		},
		"non-string value": {`{"provider":"cloudflare","credentials":{"api_token":5}}`, "", idem},
		"unknown field":    {`{"provider":"cloudflare","credentials":{"api_token":"t"},"secret":"x"}`, "", idem},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api, f := newAPI(t, nil)
			w := do(t, api, reqSpec{method: "POST", path: "/v1/domains/dom_1/dns-connection", headers: tc.headers, body: tc.body})
			require.Equal(t, 400, w.Code, w.Body.String())
			assert.NotContains(t, w.Body.String(), restCanary, "a credential value is never echoed")
			assert.Zero(t, f.callCount())
		})
	}
}

func TestApplyDNSPlanRejectsBadBody(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, nil)
	w := do(t, api, reqSpec{method: "POST", path: "/v1/domains/dom_1/dns-connection/apply", body: `{"dry_run":"yes"}`})
	require.Equal(t, 400, w.Code)
	assert.Zero(t, f.callCount())
}

func TestDNSProviderErrorInProblem(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, nil)
	f.setFail(reason.NewError(reason.InvalidArgument, "The DNS provider rejected the credentials.", map[string]string{"dns_provider_error": "auth_failed"}))
	w := do(t, api, reqSpec{method: "POST", path: "/v1/domains/dom_1/dns-connection/apply"})
	require.Equal(t, 400, w.Code)
	m := decode(t, w)
	assert.Equal(t, "auth_failed", m["dns_provider_error"])
	assert.Equal(t, "The DNS provider rejected the credentials.", m["detail"])

	f.setFail(reason.NewError(reason.Unavailable, "x", map[string]string{"dns_provider_error": "Not A Code <script>"}))
	w = do(t, api, reqSpec{method: "POST", path: "/v1/domains/dom_1/dns-connection/apply"})
	require.Equal(t, 503, w.Code)
	assert.NotContains(t, decode(t, w), "dns_provider_error", "only code-shaped values are copied")
}
