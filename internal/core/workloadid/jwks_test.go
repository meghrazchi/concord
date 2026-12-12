package workloadid_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/workloadid"
)

// clock is a movable time source.
type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

func remoteKeys(t *testing.T, cluster *fakeCluster, clk *clock, tokenFile string) *workloadid.RemoteKeys {
	t.Helper()
	keys, err := workloadid.NewRemoteKeys(workloadid.RemoteKeysConfig{
		APIURL: cluster.URL, Issuer: testIssuer, TokenFile: tokenFile, HTTPClient: cluster.Client(),
		MinRefreshInterval: time.Minute, Now: clk.Now,
	})
	require.NoError(t, err)
	return keys
}

func TestRemoteKeysCachesAcrossTokens(t *testing.T) {
	t.Parallel()
	first := newRSASigner(t, "key-1")
	cluster := newFakeCluster(t, first)
	keys := remoteKeys(t, cluster, &clock{now: testNow}, "")

	for range 5 {
		key, err := keys.Key(t.Context(), "key-1")
		require.NoError(t, err)
		assert.NotNil(t, key)
	}

	discoveries, keyFetches := cluster.fetchCounts()
	assert.Equal(t, 1, discoveries)
	assert.Equal(t, 1, keyFetches, "the key set is fetched once, not per token")
}

func TestRemoteKeysRefreshesWhenTheClusterRotatesItsKey(t *testing.T) {
	t.Parallel()
	old, rotated := newRSASigner(t, "key-old"), newRSASigner(t, "key-new")
	cluster := newFakeCluster(t, old)
	clk := &clock{now: testNow}
	keys := remoteKeys(t, cluster, clk, "")
	_, err := keys.Key(t.Context(), "key-old")
	require.NoError(t, err)

	cluster.setKeys(old, rotated) // the cluster starts signing with a new key
	clk.now = clk.now.Add(2 * time.Minute)
	key, err := keys.Key(t.Context(), "key-new")

	require.NoError(t, err)
	assert.NotNil(t, key)
	_, keyFetches := cluster.fetchCounts()
	assert.Equal(t, 2, keyFetches)
}

func TestRemoteKeysBoundsTheRefreshRate(t *testing.T) {
	t.Parallel()
	cluster := newFakeCluster(t, newRSASigner(t, "key-1"))
	clk := &clock{now: testNow}
	keys := remoteKeys(t, cluster, clk, "")
	_, err := keys.Key(t.Context(), "key-1")
	require.NoError(t, err)

	for range 20 { // an attacker sends tokens with random key IDs
		_, err = keys.Key(t.Context(), "random")
		require.ErrorIs(t, err, workloadid.ErrUnknownKey)
	}
	_, keyFetches := cluster.fetchCounts()
	assert.Equal(t, 1, keyFetches, "unknown key IDs inside the interval do not reach the API server")

	clk.now = clk.now.Add(time.Minute)
	_, err = keys.Key(t.Context(), "random")
	require.ErrorIs(t, err, workloadid.ErrUnknownKey)
	_, keyFetches = cluster.fetchCounts()
	assert.Equal(t, 2, keyFetches, "one refresh per interval")
}

func TestRemoteKeysDropsAKeyTheClusterNoLongerPublishes(t *testing.T) {
	t.Parallel()
	retired, current := newRSASigner(t, "key-retired"), newRSASigner(t, "key-current")
	cluster := newFakeCluster(t, retired, current)
	clk := &clock{now: testNow}
	keys := remoteKeys(t, cluster, clk, "")
	_, err := keys.Key(t.Context(), "key-retired")
	require.NoError(t, err)

	cluster.setKeys(current)
	clk.now = clk.now.Add(2 * time.Minute)
	_, err = keys.Key(t.Context(), "key-unseen")
	require.ErrorIs(t, err, workloadid.ErrUnknownKey)

	_, err = keys.Key(t.Context(), "key-retired")
	assert.ErrorIs(t, err, workloadid.ErrUnknownKey, "a retired key stops verifying once the cluster drops it")
}

func TestRemoteKeysFailureIsBoundedAndRecovers(t *testing.T) {
	t.Parallel()
	cluster := newFakeCluster(t, newRSASigner(t, "key-1"))
	cluster.setFailing(true)
	clk := &clock{now: testNow}
	keys := remoteKeys(t, cluster, clk, "")

	_, err := keys.Key(t.Context(), "key-1")
	require.ErrorIs(t, err, workloadid.ErrKeysUnavailable)
	_, err = keys.Key(t.Context(), "key-1")
	require.ErrorIs(t, err, workloadid.ErrUnknownKey, "a failed fetch is not retried inside the interval")

	cluster.setFailing(false)
	clk.now = clk.now.Add(time.Minute)
	_, err = keys.Key(t.Context(), "key-1")
	assert.NoError(t, err)
}

func TestRemoteKeysKeepsServingCachedKeysWhenTheAPIServerFails(t *testing.T) {
	t.Parallel()
	cluster := newFakeCluster(t, newRSASigner(t, "key-1"))
	clk := &clock{now: testNow}
	keys := remoteKeys(t, cluster, clk, "")
	_, err := keys.Key(t.Context(), "key-1")
	require.NoError(t, err)

	cluster.setFailing(true)
	clk.now = clk.now.Add(time.Hour)
	_, err = keys.Key(t.Context(), "key-1")

	assert.NoError(t, err)
}

func TestRemoteKeysSendsTheCoresTokenToTheAPIServerOnly(t *testing.T) {
	t.Parallel()
	cluster := newFakeCluster(t, newRSASigner(t, "key-1"))
	keys := remoteKeys(t, cluster, &clock{now: testNow}, writeFile(t, "core-token\n"))

	_, err := keys.Key(t.Context(), "key-1")

	require.NoError(t, err)
	assert.Equal(t, []string{"Bearer core-token", "Bearer core-token"}, cluster.authorizations(),
		"both requests went to the API server (the jwks_uri host in the document is not followed)")
}

func TestRemoteKeysRejectsBadDiscovery(t *testing.T) {
	t.Parallel()
	t.Run("another issuer", func(t *testing.T) {
		t.Parallel()
		cluster := newFakeCluster(t, newRSASigner(t, "key-1"))
		cluster.setIssuer("https://other.example")

		_, err := remoteKeys(t, cluster, &clock{now: testNow}, "").Key(t.Context(), "key-1")

		assert.ErrorIs(t, err, workloadid.ErrKeysUnavailable)
	})
	t.Run("missing token file", func(t *testing.T) {
		t.Parallel()
		cluster := newFakeCluster(t, newRSASigner(t, "key-1"))

		_, err := remoteKeys(t, cluster, &clock{now: testNow}, filepath.Join(t.TempDir(), "missing")).Key(t.Context(), "key-1")

		assert.ErrorIs(t, err, workloadid.ErrKeysUnavailable)
	})
	t.Run("not JSON", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }))
		t.Cleanup(server.Close)
		keys, err := workloadid.NewRemoteKeys(workloadid.RemoteKeysConfig{APIURL: server.URL, Issuer: testIssuer, HTTPClient: server.Client()})
		require.NoError(t, err)

		_, err = keys.Key(t.Context(), "key-1")

		assert.ErrorIs(t, err, workloadid.ErrKeysUnavailable)
	})
}

func TestRemoteKeysSkipsKeysItCannotUse(t *testing.T) {
	t.Parallel()
	good := newRSASigner(t, "good")
	tests := []struct {
		name string
		jwk  map[string]string
	}{
		{name: "encryption key", jwk: badVariant(good, "use", "enc")},
		{name: "unsupported key type", jwk: map[string]string{"kty": "oct", "kid": "bad", "k": "AAAA"}},
		{name: "no key ID", jwk: withField(good.jwk(), "kid", "")},
		{name: "weak RSA key", jwk: map[string]string{"kty": "RSA", "kid": "bad", "n": "AQAB", "e": "AQAB"}},
		{name: "bad RSA exponent", jwk: badVariant(good, "e", "AA")},
		{name: "undecodable modulus", jwk: badVariant(good, "n", "!!")},
		{name: "unsupported curve", jwk: map[string]string{"kty": "EC", "kid": "bad", "crv": "P-521", "x": "AQ", "y": "AQ"}},
		{name: "point not on the curve", jwk: map[string]string{"kty": "EC", "kid": "bad", "crv": "P-256", "x": "AQ", "y": "AQ"}},
		{name: "coordinate too large", jwk: map[string]string{"kty": "EC", "kid": "bad", "crv": "P-256", "x": "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE", "y": "AQ"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cluster := newFakeCluster(t, good)
			cluster.keys = append(cluster.keys, tt.jwk)
			keys := remoteKeys(t, cluster, &clock{now: testNow}, "")

			_, err := keys.Key(t.Context(), "good")
			require.NoError(t, err, "the usable key is still served")

			_, err = keys.Key(t.Context(), tt.jwk["kid"])
			assert.Error(t, err, "the unusable key is not")
		})
	}
}

// badVariant is the signer's JWK under the key ID "bad" with one field replaced.
func badVariant(s signer, name, value string) map[string]string {
	return withField(withField(s.jwk(), "kid", "bad"), name, value)
}

func withField(jwk map[string]string, name, value string) map[string]string {
	out := map[string]string{}
	for k, v := range jwk {
		out[k] = v
	}
	out[name] = value
	return out
}

func TestRemoteKeysWithoutAnyUsableKeyIsUnavailable(t *testing.T) {
	t.Parallel()
	cluster := newFakeCluster(t)

	_, err := remoteKeys(t, cluster, &clock{now: testNow}, "").Key(t.Context(), "key-1")

	assert.ErrorIs(t, err, workloadid.ErrKeysUnavailable)
}

func TestNewRemoteKeysValidatesItsConfig(t *testing.T) {
	t.Parallel()
	client := &http.Client{}
	tests := []struct {
		name string
		cfg  workloadid.RemoteKeysConfig
	}{
		{name: "not a URL", cfg: workloadid.RemoteKeysConfig{APIURL: "kubernetes", Issuer: testIssuer, HTTPClient: client}},
		{name: "no issuer", cfg: workloadid.RemoteKeysConfig{APIURL: "https://k", HTTPClient: client}},
		{name: "no client", cfg: workloadid.RemoteKeysConfig{APIURL: "https://k", Issuer: testIssuer}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := workloadid.NewRemoteKeys(tt.cfg)

			assert.Error(t, err)
		})
	}
}

func TestNewHTTPClientTrustsTheClusterCA(t *testing.T) {
	t.Parallel()
	tls := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(tls.Close)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tls.Certificate().Raw})

	t.Run("with the cluster CA", func(t *testing.T) {
		t.Parallel()
		client, err := workloadid.NewHTTPClient(writeFile(t, string(caPEM)), time.Second)
		require.NoError(t, err)

		response, err := getURL(t, client, tls.URL)

		require.NoError(t, err)
		_ = response.Body.Close()
	})
	t.Run("without it the certificate is refused", func(t *testing.T) {
		t.Parallel()
		client, err := workloadid.NewHTTPClient("", time.Second)
		require.NoError(t, err)

		response, err := getURL(t, client, tls.URL)
		if response != nil {
			_ = response.Body.Close()
		}

		assert.Error(t, err)
	})
	t.Run("a missing or empty CA file is an error", func(t *testing.T) {
		t.Parallel()
		_, err := workloadid.NewHTTPClient(filepath.Join(t.TempDir(), "missing"), time.Second)
		require.Error(t, err)
		_, err = workloadid.NewHTTPClient(writeFile(t, "not a certificate"), time.Second)
		assert.Error(t, err)
	})
}

func getURL(t *testing.T, client *http.Client, url string) (*http.Response, error) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	require.NoError(t, err)
	return client.Do(request)
}

func TestRemoteKeysServesAP384Key(t *testing.T) {
	t.Parallel()
	cluster := newFakeCluster(t, newECSignerOn(t, "p384", elliptic.P384()))

	key, err := remoteKeys(t, cluster, &clock{now: testNow}, "").Key(t.Context(), "p384")

	require.NoError(t, err)
	assert.IsType(t, &ecdsa.PublicKey{}, key)
}

func TestRemoteKeysKeyFetchFailures(t *testing.T) {
	t.Parallel()
	t.Run("jwks_uri without a path", func(t *testing.T) {
		t.Parallel()
		cluster := newFakeCluster(t, newRSASigner(t, "key-1"))
		cluster.setJWKSURI("https://public.example.invalid")

		_, err := remoteKeys(t, cluster, &clock{now: testNow}, "").Key(t.Context(), "key-1")

		assert.ErrorIs(t, err, workloadid.ErrKeysUnavailable)
	})
	t.Run("key set endpoint fails", func(t *testing.T) {
		t.Parallel()
		cluster := newFakeCluster(t, newRSASigner(t, "key-1"))
		cluster.setKeysFailing(true)

		_, err := remoteKeys(t, cluster, &clock{now: testNow}, "").Key(t.Context(), "key-1")

		assert.ErrorIs(t, err, workloadid.ErrKeysUnavailable)
	})
	t.Run("transport error", func(t *testing.T) {
		t.Parallel()
		failing := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		})}
		keys, err := workloadid.NewRemoteKeys(workloadid.RemoteKeysConfig{
			APIURL: "https://kubernetes.default.svc", Issuer: testIssuer, HTTPClient: failing,
		})
		require.NoError(t, err)

		_, err = keys.Key(t.Context(), "key-1")

		assert.ErrorIs(t, err, workloadid.ErrKeysUnavailable)
	})
}

// roundTripFunc is an http.RoundTripper from a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestRemoteKeysConcurrentMissesShareOneFetch starts many lookups of a key
// the cache does not hold yet: they share refreshes instead of each fetching.
func TestRemoteKeysConcurrentMissesShareOneFetch(t *testing.T) {
	t.Parallel()
	cluster := newFakeCluster(t, newRSASigner(t, "key-1"))
	keys := remoteKeys(t, cluster, &clock{now: testNow}, "")

	const lookups = 20
	var wg sync.WaitGroup
	errs := make(chan error, lookups)
	for range lookups {
		wg.Go(func() {
			_, err := keys.Key(t.Context(), "key-1")
			errs <- err
		})
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
	_, keyFetches := cluster.fetchCounts()
	assert.Equal(t, 1, keyFetches, "the clock does not move, so the refresh interval allows one fetch")
}
