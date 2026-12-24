package httpapi

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/clientip"
)

func TestResolveClient(t *testing.T) {
	t.Parallel()
	trusted, err := ParseTrustedProxies("10.0.0.0/8, 192.0.2.10, ::1")
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		trusted []netip.Prefix
		peer    string
		xff     []string
		want    string
	}{
		"no trusted proxies: the header is ignored": {nil, "10.0.0.5:1", []string{"198.51.100.1"}, "10.0.0.5"},
		"untrusted peer: the header is ignored":     {trusted, "203.0.113.7:1", []string{"198.51.100.1"}, "203.0.113.7"},
		"trusted peer: the client it reports":       {trusted, "10.0.0.5:1", []string{"198.51.100.1"}, "198.51.100.1"},
		"entries the client wrote are not believed": {trusted, "10.0.0.5:1", []string{"6.6.6.6, 198.51.100.1"}, "198.51.100.1"},
		"trusted hops are skipped":                  {trusted, "10.0.0.5:1", []string{"198.51.100.1, 10.1.1.1", "192.0.2.10"}, "198.51.100.1"},
		"only trusted hops: the left-most":          {trusted, "10.0.0.5:1", []string{"10.2.2.2, 10.1.1.1"}, "10.2.2.2"},
		"garbage stops at the last trusted hop":     {trusted, "10.0.0.5:1", []string{"198.51.100.1, garbage, 10.1.1.1"}, "10.1.1.1"},
		"no header: the proxy":                      {trusted, "10.0.0.5:1", nil, "10.0.0.5"},
		"IPv6 proxy, mapped client":                 {trusted, "[::1]:1", []string{"::ffff:198.51.100.3"}, "198.51.100.3"},
		"unparsable peer":                           {trusted, "pipe", []string{"198.51.100.1"}, "pipe"},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
		r.RemoteAddr = tc.peer
		for _, v := range tc.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		assert.Equal(t, tc.want, clientip.Resolve(tc.trusted, r), name)
	}
}

func TestResolveClientBoundsHops(t *testing.T) {
	t.Parallel()
	trusted, err := ParseTrustedProxies("10.0.0.0/8")
	require.NoError(t, err)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	r.RemoteAddr = "10.0.0.5:1"
	r.Header.Add("X-Forwarded-For", "198.51.100.1")
	for range 25 {
		r.Header.Add("X-Forwarded-For", "10.9.9.9")
	}
	assert.Equal(t, "10.9.9.9", clientip.Resolve(trusted, r), "the walk stops after 20 hops")
}

func TestParseTrustedProxies(t *testing.T) {
	t.Parallel()
	got, err := ParseTrustedProxies(" 10.1.2.3/8 ,, 192.0.2.1,::ffff:192.0.2.2 , 2001:db8::/32")
	require.NoError(t, err)
	assert.Equal(t, []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("192.0.2.1/32"),
		netip.MustParsePrefix("192.0.2.2/32"), netip.MustParsePrefix("2001:db8::/32"),
	}, got)
	none, err := ParseTrustedProxies("")
	require.NoError(t, err)
	assert.Empty(t, none)
	_, err = ParseTrustedProxies("10.0.0.0/8,nope")
	require.Error(t, err)
}

func TestRemoteHostOutsideMiddleware(t *testing.T) {
	t.Parallel()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	r.RemoteAddr = "192.0.2.4:443"
	assert.Equal(t, "192.0.2.4", remoteHost(r))
}
