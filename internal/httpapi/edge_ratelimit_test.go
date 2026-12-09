package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/clock"
	pvalkey "github.com/meghrazchi/concord/internal/platform/ratelimit/valkey"
)

func sharedLimiter(t *testing.T, addr string, clk clock.Clock) *pvalkey.Limiter {
	t.Helper()
	l, err := pvalkey.New(pvalkey.Config{URL: "valkey://" + addr, Timeout: 5 * time.Second, BreakerThreshold: 1000}, clk)
	require.NoError(t, err)
	t.Cleanup(l.Close)
	return l
}

func policyFrom(t *testing.T, e *edgeEnv, client string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/.well-known/mta-sts.txt", http.NoBody)
	r.Host, r.RemoteAddr = "mta-sts.acme.test", client+":4000"
	w := httptest.NewRecorder()
	e.edge.ServeHTTP(w, r)
	return w
}

func fallbackCount(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "concord_edge_ratelimit_fallback_total" {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, dp := range sum.DataPoints {
				reason, _ := dp.Attributes.Value("reason")
				out[reason.AsString()] += dp.Value
			}
		}
	}
	return out
}

// Two replicas, each with its own client to the same Valkey, share one
// limit per client address: the per-replica limit of THREAT_MODEL T28 is
// gone while Valkey answers.
func TestEdgeRateLimitIsSharedAcrossReplicas(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	start := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	clk := clock.NewManual(start)
	replica := func() *edgeEnv {
		return newEdgeEnv(t, func(o *httpapi.EdgeOptions) {
			o.RateLimit = httpapi.RateLimit{Rate: 1, Burst: 3}
			o.SharedLimiter = sharedLimiter(t, server.Addr(), clk)
			o.Now = clk.Now
		})
	}
	replicaA, replicaB := replica(), replica()

	assert.Equal(t, http.StatusOK, policyFrom(t, replicaA, "198.51.100.7").Code)
	assert.Equal(t, http.StatusOK, policyFrom(t, replicaB, "198.51.100.7").Code)
	w := policyFrom(t, replicaA, "198.51.100.7")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "3", w.Header().Get("RateLimit-Limit"))
	assert.Equal(t, "0", w.Header().Get("RateLimit-Remaining"))
	assert.Equal(t, "3", w.Header().Get("RateLimit-Reset"), "3 requests per 3 seconds")

	w = policyFrom(t, replicaB, "198.51.100.7")
	assert.Equal(t, http.StatusTooManyRequests, w.Code, "the other replica sees the same counter")
	assert.Equal(t, "3", w.Header().Get("Retry-After"))
	assert.Equal(t, http.StatusOK, policyFrom(t, replicaB, "198.51.100.8").Code, "another client has its own window")

	for _, k := range server.Keys() {
		assert.True(t, strings.HasPrefix(k, "rl:edge:ip:"), k)
		assert.NotContains(t, k, "198.51.100", "client addresses are hashed")
	}

	clk.Advance(3 * time.Second)
	server.FastForward(3 * time.Second)
	assert.Equal(t, http.StatusOK, policyFrom(t, replicaA, "198.51.100.7").Code, "the window ends")
}

// When Valkey fails the replica's own limiter decides: the edge neither
// fails open nor fails requests, and the fallback is counted.
func TestEdgeRateLimitFallsBackPerReplica(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	env := newEdgeEnv(t, func(o *httpapi.EdgeOptions) {
		o.RateLimit = httpapi.RateLimit{Rate: 1, Burst: 2}
		o.SharedLimiter = sharedLimiter(t, server.Addr(), clock.Real{})
		o.Meter = meter
	})
	assert.Equal(t, http.StatusOK, policyFrom(t, env, "198.51.100.7").Code)
	assert.Empty(t, fallbackCount(t, reader))

	server.SetError("ERR down")
	assert.Equal(t, http.StatusOK, policyFrom(t, env, "198.51.100.7").Code, "Valkey down does not take the edge down")
	assert.Equal(t, http.StatusOK, policyFrom(t, env, "198.51.100.7").Code)
	w := policyFrom(t, env, "198.51.100.7")
	assert.Equal(t, http.StatusTooManyRequests, w.Code, "the per-replica bucket still limits: no fail-open")
	assert.Equal(t, "2", w.Header().Get("RateLimit-Limit"))
	assert.Equal(t, map[string]int64{"unavailable": 3}, fallbackCount(t, reader))

	server.SetError("")
	assert.Equal(t, http.StatusOK, policyFrom(t, env, "198.51.100.7").Code, "the shared limiter decides again")
	assert.Equal(t, map[string]int64{"unavailable": 3}, fallbackCount(t, reader))
}

type failingLimiter struct{ err error }

func (f failingLimiter) Allow(context.Context, string, pvalkey.Limit, int) (pvalkey.Decision, error) {
	return pvalkey.Decision{}, f.err
}

func TestEdgeRateLimitCountsOtherFailures(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	e := newEdgeEnv(t, func(o *httpapi.EdgeOptions) {
		o.SharedLimiter = failingLimiter{errors.New("boom")}
		o.Meter = meter
	})
	assert.Equal(t, http.StatusOK, policyFrom(t, e, "198.51.100.7").Code)
	assert.Equal(t, map[string]int64{"error": 1}, fallbackCount(t, reader))
}
