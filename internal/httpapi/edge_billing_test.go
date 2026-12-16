package httpapi_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/httpapi"
)

func postWebhook(t *testing.T, env *edgeEnv, host, body, signature string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/stripe", strings.NewReader(body))
	r.Host = host
	if signature != "" {
		r.Header.Set("Stripe-Signature", signature)
	}
	w := httptest.NewRecorder()
	env.edge.ServeHTTP(w, r)
	return w
}

func TestEdgeBillingWebhookForwardsTheRawBody(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	body := "{\"id\": \"evt_1\",\n \"type\":\"invoice.payment_failed\"}  \n"

	recorder := postWebhook(t, env, unsubHost, body, goodSignature)

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Len(t, env.core.webhooks, 1)
	assert.Equal(t, body, string(env.core.webhooks[0].GetBody()), "the signed bytes reach the core untouched")
	assert.Equal(t, goodSignature, env.core.webhooks[0].GetSignature())
	assert.Equal(t, []string{"Bearer " + edgeTok}, env.core.auth)
	assert.NotContains(t, env.logs.String(), "evt_1", "the body is never logged")
	assert.Contains(t, env.logs.String(), "billing webhook handled")
}

func TestEdgeBillingWebhookRefusals(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		host, body, signature string
		coreFails             error
		want                  int
	}{
		"no signature header":     {unsubHost, "{}", "", nil, http.StatusBadRequest},
		"an oversized signature":  {unsubHost, "{}", strings.Repeat("v", 2049), nil, http.StatusBadRequest},
		"a signature that fails":  {unsubHost, "{}", "t=1,v1=bad", nil, http.StatusBadRequest},
		"a body over the limit":   {unsubHost, strings.Repeat("x", httpapi.MaxBillingWebhookBytes+1), goodSignature, nil, http.StatusRequestEntityTooLarge},
		"another host":            {"other.concord.test", "{}", goodSignature, nil, http.StatusNotFound},
		"a deployment without it": {unsubHost, "{}", goodSignature, connect.NewError(connect.CodeNotFound, nil), http.StatusNotFound},
		"a core that is down":     {unsubHost, "{}", goodSignature, connect.NewError(connect.CodeUnavailable, nil), http.StatusServiceUnavailable},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newEdgeEnv(t, nil)
			env.core.err = tc.coreFails

			recorder := postWebhook(t, env, tc.host, tc.body, tc.signature)

			assert.Equal(t, tc.want, recorder.Code)
			if tc.want == http.StatusServiceUnavailable {
				assert.NotEmpty(t, recorder.Header().Get("Retry-After"), "the provider is told to retry")
			}
		})
	}
}

func TestEdgeBillingWebhookOtherBodiesStayCapped(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)

	recorder := env.do(t, http.MethodPost, unsubHost, "/u/"+goodToken, formType, strings.NewReader(strings.Repeat("x", httpapi.MaxEdgeBodyBytes+1)))

	assert.NotEqual(t, http.StatusOK, recorder.Code, "only the webhook may carry a large body")
	assert.Empty(t, env.core.unsubscribed)
}

func TestEdgeBillingWebhookHasItsOwnRateLimit(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, func(opts *httpapi.EdgeOptions) { opts.RateLimit = httpapi.RateLimit{Rate: 1, Burst: 1} })

	for i := range 30 {
		recorder := postWebhook(t, env, unsubHost, "{}", goodSignature)
		require.Equal(t, http.StatusOK, recorder.Code, "request %d: the one-click limit does not throttle the provider's retries", i)
	}
}
