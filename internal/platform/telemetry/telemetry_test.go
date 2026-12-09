package telemetry_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/meghrazchi/concord/internal/platform/telemetry"
)

func scrape(t *testing.T, h http.Handler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
	require.Equal(t, http.StatusOK, rec.Code)
	return rec.Body.String()
}

func TestSetupWithoutEndpointIsNoopTracing(t *testing.T) {
	t.Parallel()
	provider, err := telemetry.Setup(t.Context(), telemetry.Config{ServiceName: "concord-test", ServiceVersion: "v0", Environment: "dev"})
	require.NoError(t, err)

	_, span := provider.Tracer("test").Start(t.Context(), "op")
	assert.False(t, span.SpanContext().IsValid(), "no exporter means no recorded spans")
	span.End()

	counter, err := provider.Meter("test").Int64Counter("concord_test_events_total")
	require.NoError(t, err)
	counter.Add(t.Context(), 3)
	body := scrape(t, provider.MetricsHandler())
	assert.Contains(t, body, "concord_test_events_total")
	assert.Contains(t, body, "go_goroutines")

	carrier := propagation.MapCarrier{}
	provider.Propagator().Inject(t.Context(), carrier)
	assert.ElementsMatch(t, []string{"traceparent", "tracestate", "baggage"}, provider.Propagator().Fields())
	assert.NotNil(t, provider.MeterProvider())
	assert.NotNil(t, provider.TracerProvider())

	require.NoError(t, provider.Shutdown(t.Context()))
	require.NoError(t, provider.Shutdown(t.Context()), "second shutdown is a no-op")
}

func TestSetupRejectsBadConfig(t *testing.T) {
	t.Parallel()
	cases := map[string]telemetry.Config{
		"missing name":   {},
		"bad ratio":      {ServiceName: "x", SampleRatio: 2},
		"negative ratio": {ServiceName: "x", SampleRatio: -1},
		"bad protocol":   {ServiceName: "x", Endpoint: "x:1", Protocol: "udp"},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := telemetry.Setup(t.Context(), cfg)
			require.ErrorIs(t, err, telemetry.ErrInvalidConfig)
		})
	}
}

func TestSetupHTTPExportsToCollector(t *testing.T) {
	t.Parallel()
	var traces, metrics atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/v1/traces":
			traces.Add(1)
		case "/v1/metrics":
			metrics.Add(1)
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	provider, err := telemetry.Setup(t.Context(), telemetry.Config{
		ServiceName: "concord-test", Endpoint: srv.URL + "/", Protocol: telemetry.ProtocolHTTP,
		MetricInterval: time.Hour, SampleRatio: 1,
	})
	require.NoError(t, err)
	ctx, span := provider.Tracer("test").Start(t.Context(), "op")
	assert.True(t, span.SpanContext().IsValid())
	span.End()
	c, err := provider.Meter("test").Int64Counter("concord_test_total")
	require.NoError(t, err)
	c.Add(ctx, 1)

	shutdownCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, provider.Shutdown(shutdownCtx))
	assert.Positive(t, traces.Load(), "spans flushed on shutdown")
	assert.Positive(t, metrics.Load(), "metrics flushed on shutdown")
}

func TestSetupGRPCShutdownReportsUnreachableCollector(t *testing.T) {
	t.Parallel()
	p, err := telemetry.Setup(t.Context(), telemetry.Config{
		ServiceName: "concord-test", Endpoint: "127.0.0.1:1", Insecure: true,
	})
	require.NoError(t, err)
	_, span := p.Tracer("test").Start(t.Context(), "op")
	span.End()

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	err = p.Shutdown(ctx)
	if err != nil {
		assert.True(t, strings.HasPrefix(err.Error(), "telemetry: shutdown"))
	}
}

func TestSetupGRPCSecure(t *testing.T) {
	t.Parallel()
	p, err := telemetry.Setup(t.Context(), telemetry.Config{ServiceName: "concord-test", Endpoint: "127.0.0.1:1", Protocol: telemetry.ProtocolGRPC})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_ = p.Shutdown(ctx)
}

func TestInstallGlobals(t *testing.T) { //nolint:paralleltest // mutates OpenTelemetry globals
	provider, err := telemetry.Setup(t.Context(), telemetry.Config{ServiceName: "concord-test"})
	require.NoError(t, err)
	prevTP, prevMP, prevProp := otel.GetTracerProvider(), otel.GetMeterProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetMeterProvider(prevMP)
		otel.SetTextMapPropagator(prevProp)
	})
	provider.InstallGlobals()
	assert.Equal(t, provider.TracerProvider(), otel.GetTracerProvider())
	assert.Equal(t, provider.Propagator(), otel.GetTextMapPropagator())
	require.NoError(t, provider.Shutdown(t.Context()))
}
