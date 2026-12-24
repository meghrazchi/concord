package clientip_test

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/clientip"
)

func TestResolveBelievesForwardedForOnlyFromATrustedPeer(t *testing.T) {
	t.Parallel()
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	tests := []struct {
		name, peer, forwarded, want string
		trusted                     []netip.Prefix
	}{
		{name: "no proxies", peer: "203.0.113.5:1", forwarded: "1.2.3.4", want: "203.0.113.5"},
		{name: "untrusted peer", peer: "203.0.113.5:1", forwarded: "1.2.3.4", trusted: trusted, want: "203.0.113.5"},
		{name: "trusted peer", peer: "10.0.0.1:1", forwarded: "6.6.6.6, 203.0.113.9", trusted: trusted, want: "203.0.113.9"},
		{name: "unparsable entry", peer: "10.0.0.1:1", forwarded: "junk", trusted: trusted, want: "10.0.0.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
			r.RemoteAddr = tt.peer
			r.Header.Set("X-Forwarded-For", tt.forwarded)
			assert.Equal(t, tt.want, clientip.Resolve(tt.trusted, r))
		})
	}
}

type recorder struct{ got string }

func (r *recorder) Do(req *http.Request) (*http.Response, error) {
	r.got = req.Header.Get(clientip.Header)
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func TestForwardSetsTheAddressAndDropsAPresentedOne(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ address, want string }{{"203.0.113.9", "203.0.113.9"}, {"", ""}} {
		sink := &recorder{}
		ctx := clientip.With(t.Context(), tt.address)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://core.invalid/", http.NoBody)
		require.NoError(t, err)
		req.Header.Set(clientip.Header, "6.6.6.6")
		resp, err := clientip.Forward(sink).Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, tt.want, sink.got)
	}
}

func TestParsePrefixes(t *testing.T) {
	t.Parallel()
	got, err := clientip.ParsePrefixes(" 10.0.0.1 ,2001:db8::1/32,")
	require.NoError(t, err)
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.0.0.1/32"), netip.MustParsePrefix("2001:db8::/32")}, got)
	_, err = clientip.ParsePrefixes("nope")
	require.Error(t, err)
}
