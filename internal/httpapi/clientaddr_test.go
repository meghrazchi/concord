package httpapi_test

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/httpapi"
)

var ingress = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}

// get sends an unauthenticated request through the proxy at peer on behalf
// of the client written in X-Forwarded-For.
func get(t *testing.T, h http.Handler, peer, xff string) int {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/openapi.json", http.NoBody)
	r.RemoteAddr = peer
	if xff != "" {
		r.Header.Set("X-Forwarded-For", xff)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

// Regression: behind the ingress every request has the same TCP peer; two
// clients must still get their own per-address buckets, and a client cannot
// pick another's bucket by writing X-Forwarded-For itself.
func TestClientsBehindTrustedProxyHaveOwnBuckets(t *testing.T) {
	t.Parallel()
	clk := &manualClock{t: fixedTime}
	api, _ := newAPI(t, func(o *httpapi.Options) {
		o.RateLimit = httpapi.RateLimit{Rate: 1, Burst: 1}
		o.Now = clk.Now
		o.TrustedProxies = ingress
	})
	assert.Equal(t, http.StatusOK, get(t, api, "10.0.0.5:4000", "198.51.100.1"))
	assert.Equal(t, http.StatusTooManyRequests, get(t, api, "10.0.0.5:4001", "198.51.100.1"))
	assert.Equal(t, http.StatusOK, get(t, api, "10.0.0.5:4002", "198.51.100.2"), "another client, same proxy")
	assert.Equal(t, http.StatusTooManyRequests, get(t, api, "10.0.0.5:4003", "198.51.100.77, 198.51.100.1"),
		"an entry the client wrote is not believed")
	assert.Equal(t, http.StatusOK, get(t, api, "203.0.113.9:4004", "198.51.100.1"),
		"an untrusted peer is the client, whatever it writes")

	// Without trusted proxies the header is ignored: all share the peer's bucket.
	plain, _ := newAPI(t, func(o *httpapi.Options) {
		o.RateLimit = httpapi.RateLimit{Rate: 1, Burst: 1}
		o.Now = clk.Now
	})
	assert.Equal(t, http.StatusOK, get(t, plain, "10.0.0.5:4000", "198.51.100.1"))
	assert.Equal(t, http.StatusTooManyRequests, get(t, plain, "10.0.0.5:4001", "198.51.100.2"))
}

func TestConsoleSendsTheResolvedClientAddress(t *testing.T) {
	t.Parallel()
	api, f := newConsoleAPI(t, func(o *httpapi.Options) { o.TrustedProxies = ingress })
	b := &browser{t: t, api: api}
	rec := b.do("POST", "/console/v1/signup", `{"email":"a@example.com","password":"correct horse battery"}`, func(r *http.Request) {
		r.RemoteAddr = "10.0.0.5:4000"
		r.Header.Set("X-Forwarded-For", "198.51.100.1")
	})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Equal(t, "198.51.100.1", f.clients[len(f.clients)-1].GetIp())
}
