package telemetry_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/telemetry"
)

func newProvider(t *testing.T) *telemetry.Provider {
	t.Helper()
	p, err := telemetry.Setup(t.Context(), telemetry.Config{ServiceName: "concord-test"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Shutdown(context.WithoutCancel(t.Context())) })
	return p
}

// series returns the exposition lines of the metric family name.
func series(body, name string) []string {
	var out []string
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, name) {
			out = append(out, line)
		}
	}
	return out
}

// labelSets returns only the {label="value",...} part of each exposition
// line. Absence checks for leaked request data look here, never at whole
// lines: a sample value or duration sum can contain any digits by chance.
func labelSets(lines []string) string {
	var out []string
	for _, line := range lines {
		start, end := strings.IndexByte(line, '{'), strings.LastIndexByte(line, '}')
		if start >= 0 && end > start {
			out = append(out, line[start:end+1])
		}
	}
	return strings.Join(out, "\n")
}

func TestCentralBucketsByUnit(t *testing.T) {
	t.Parallel()
	provider := newProvider(t)
	meter := provider.Meter("test")
	seconds, err := meter.Float64Histogram("concord_test_duration_seconds", metric.WithUnit("s"))
	require.NoError(t, err)
	seconds.Record(t.Context(), 0.03)
	own, err := meter.Float64Histogram("concord_test_check_duration_seconds", metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.0001, 0.001))
	require.NoError(t, err)
	own.Record(t.Context(), 0.0005)
	ms, err := meter.Int64Histogram("concord_test_rpc_duration", metric.WithUnit("ms"))
	require.NoError(t, err)
	ms.Record(t.Context(), 30)
	size, err := meter.Int64Histogram("concord_test_size", metric.WithUnit("By"))
	require.NoError(t, err)
	size.Record(t.Context(), 2000)
	ratio, err := meter.Float64Histogram("concord_test_ratio", metric.WithExplicitBucketBoundaries(0.5))
	require.NoError(t, err)
	ratio.Record(t.Context(), 0.1)

	body := scrape(t, provider.MetricsHandler())
	for _, b := range telemetry.DurationBuckets() {
		assert.Contains(t, body, `concord_test_duration_seconds_bucket{le="`+trimFloat(b)+`"}`)
	}
	assert.Contains(t, body, `concord_test_duration_seconds_bucket{le="0.035"} 1`, "30 ms is below the 35 ms send SLO bucket")
	assert.Contains(t, body, `concord_test_duration_seconds_bucket{le="0.025"} 0`)
	assert.NotContains(t, body, `concord_test_duration_seconds_bucket{le="7500"}`, "no SDK default buckets")
	assert.Contains(t, body, `concord_test_check_duration_seconds_bucket{le="0.001"} 1`, "an instrument's own buckets win")
	assert.NotContains(t, body, `concord_test_check_duration_seconds_bucket{le="0.005"}`)
	assert.Contains(t, body, `concord_test_rpc_duration_milliseconds_bucket{le="35"} 1`)
	assert.Contains(t, body, `concord_test_size_bytes_bucket{le="4096"} 1`)
	assert.Contains(t, body, `concord_test_ratio_bucket{le="0.5"} 1`)
}

func trimFloat(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func TestBucketsForUnit(t *testing.T) {
	t.Parallel()
	millisecondBuckets, ok := telemetry.BucketsForUnit("ms")
	require.True(t, ok)
	secondBuckets, _ := telemetry.BucketsForUnit("s")
	require.Len(t, millisecondBuckets, len(secondBuckets))
	for i := range secondBuckets {
		assert.InDelta(t, secondBuckets[i]*1000, millisecondBuckets[i], 1e-9)
	}
	assert.Contains(t, secondBuckets, 1.0, "the 1 s transactional SLO needs a bucket at 1 s")
	assert.Contains(t, secondBuckets, 0.002, "the 2 ms Authenticate load budget (test/load/authenticate.js) needs its bucket")
	assert.Contains(t, secondBuckets, 0.001, "sub-2 ms RPCs need a finer boundary to show where the time goes")
	assert.Contains(t, secondBuckets, 0.035, "the 35 ms send latency SLO needs its bucket")
	assert.Contains(t, secondBuckets, 0.25, "the canary p99 gate needs 250 ms")
	assert.IsIncreasing(t, secondBuckets)
	size, ok := telemetry.BucketsForUnit("By")
	require.True(t, ok)
	assert.IsIncreasing(t, size)
	_, ok = telemetry.BucketsForUnit("{report}")
	assert.False(t, ok)
	secondBuckets[0] = 99
	assert.NotEqual(t, 99.0, telemetry.DurationBuckets()[0], "callers get a copy")
}

func TestViewDropsDeniedAttributes(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader), sdkmetric.WithView(telemetry.View))
	m := telemetry.WithCentralBuckets(mp).Meter("test")
	c, err := m.Int64Counter("concord_test_total")
	require.NoError(t, err)
	attrs := metric.WithAttributes(attribute.String("outcome", "ok"), attribute.String("url.path", "/v1/messages/m1"),
		attribute.String("concord.org_id", "org_1"), attribute.String("ip", "192.0.2.1"))
	c.Add(t.Context(), 1, attrs)
	c.Add(t.Context(), 1, attrs) // the cached verdicts
	g, err := m.Int64Gauge("concord_ip_dnsbl_listed")
	require.NoError(t, err)
	g.Record(t.Context(), 1, metric.WithAttributes(attribute.String("ip", "192.0.2.1"), attribute.String("rbl", "zen")))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	keys := map[string][]string{}
	for _, sm := range rm.ScopeMetrics {
		for _, mt := range sm.Metrics {
			switch d := mt.Data.(type) {
			case metricdata.Sum[int64]:
				for _, k := range d.DataPoints[0].Attributes.ToSlice() {
					keys[mt.Name] = append(keys[mt.Name], string(k.Key))
				}
			case metricdata.Gauge[int64]:
				for _, k := range d.DataPoints[0].Attributes.ToSlice() {
					keys[mt.Name] = append(keys[mt.Name], string(k.Key))
				}
			}
		}
	}
	assert.Equal(t, []string{"outcome"}, keys["concord_test_total"])
	assert.ElementsMatch(t, []string{"ip", "rbl"}, keys["concord_ip_dnsbl_listed"], "the reviewed exception is kept")
}

func TestDeniedAttribute(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		instrument, key string
		denied          bool
	}{
		"bounded label":              {"concord_x_total", "outcome", false},
		"route template":             {"http.server.request.duration", "http.route", false},
		"method":                     {"http.server.request.duration", "http.request.method", false},
		"scheme":                     {"http.server.request.duration", "url.scheme", false},
		"status":                     {"http.server.request.duration", "http.response.status_code", false},
		"rpc method":                 {"rpc.server.call.duration", "rpc.method", false},
		"connect code":               {"rpc.server.call.duration", "rpc.response.status_code", false},
		"policy type":                {"concord_tls_rpt_failure_total", "policy_type", false},
		"raw path":                   {"http.server.request.duration", "url.path", true},
		"full url":                   {"http.client.request.duration", "url.full", true},
		"user agent":                 {"http.server.request.duration", "user_agent.original", true},
		"host header":                {"http.server.request.duration", "server.address", true},
		"port":                       {"http.server.request.duration", "server.port", true},
		"peer":                       {"rpc.server.call.duration", "network.peer.address", true},
		"client address":             {"http.server.request.duration", "client.address", true},
		"email":                      {"concord_x_total", "email", true},
		"recipient domain":           {"concord_x_total", "recipient_domain", true},
		"subject":                    {"concord_x_total", "Subject", true},
		"token":                      {"concord_x_total", "token", true},
		"api key":                    {"concord_x_total", "api_key", true},
		"org id":                     {"concord_x_total", "concord.org_id", true},
		"message id":                 {"concord_x_total", "message-id", true},
		"tenant domain":              {"concord_tls_rpt_failure_total", "domain", true},
		"ip elsewhere":               {"concord_x_total", "ip", true},
		"ip on the egress inventory": {"concord_ip_dnsbl_listed", "ip", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reason, denied := telemetry.DeniedAttribute(tc.instrument, tc.key)
			assert.Equal(t, tc.denied, denied)
			assert.Equal(t, tc.denied, reason != "", "a denial names its reason")
		})
	}
}

// routeHops copies the request on the way to the mux, as the API's
// middleware does, so the instrumentation cannot see Request.Pattern.
func routeHops(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := mux.Handler(r)
		telemetry.SetHTTPRoute(r.Context(), pattern)
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, 1)))
	})
}

type ctxKey struct{}

func TestHTTPHandlerRecordsBoundedServerMetrics(t *testing.T) {
	t.Parallel()
	provider := newProvider(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/messages/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("POST /v1/send/transactional", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	direct := provider.HTTPHandler(mux, telemetry.HTTPOptions{})
	copied := provider.HTTPHandler(routeHops(mux), telemetry.HTTPOptions{TrustTraceContext: true})

	do := func(h http.Handler, method, target, host string) int {
		req := httptest.NewRequestWithContext(t.Context(), method, target, http.NoBody)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	assert.Equal(t, http.StatusOK, do(direct, http.MethodGet, "/v1/messages/msg_secret1?email=a@example.com", "attacker.example:4444"))
	assert.Equal(t, http.StatusServiceUnavailable, do(copied, http.MethodPost, "/v1/send/transactional", "api.example"))
	assert.Equal(t, http.StatusNotFound, do(direct, "BREW", "/no/such/path/xyz", "x.example"))
	do(direct, http.MethodGet, "/livez", "api.example")

	body := scrape(t, provider.MetricsHandler())
	lines := series(body, "http_server_request_duration_seconds_count")
	require.Len(t, lines, 3, "one series per route, method and status; /livez is not measured: %v", lines)
	joined := strings.Join(series(body, "http_server_"), "\n")
	assert.Contains(t, joined, `http_route="/v1/messages/{id}"`)
	assert.Contains(t, joined, `http_route="/v1/send/transactional"`, "SetHTTPRoute reaches the metric through copied requests")
	assert.Contains(t, joined, `http_response_status_code="503"`)
	assert.Contains(t, joined, `http_request_method="_OTHER"`, "unknown methods are folded")
	assert.Contains(t, body, `http_server_request_duration_seconds_bucket{http_request_method="GET",http_response_status_code="200",http_route="/v1/messages/{id}"`)
	assert.Contains(t, joined, `le="0.25"`, "the canary's 250 ms p99 gate has a bucket")
	labels := labelSets(series(body, "http_server_"))
	for _, leak := range []string{"msg_secret1", "a@example.com", "attacker", "4444", "/no/such/path", "/livez", "server_address", "server_port"} {
		assert.NotContains(t, labels, leak)
	}
	assert.NotRegexp(t, `http_server_request_duration_seconds_bucket\{[^}]*le="7500"`, body)
}

func TestHTTPHandlerSpans(t *testing.T) {
	t.Parallel()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	p := telemetry.NewForTest(tp)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/messages/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	const parent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	for _, trusted := range []bool{false, true} {
		h := p.HTTPHandler(routeHops(mux), telemetry.HTTPOptions{TrustTraceContext: trusted})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/messages/m1", http.NoBody)
		req.Header.Set("Traceparent", parent)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	spans := rec.Ended()
	require.Len(t, spans, 2)
	for _, s := range spans {
		assert.Equal(t, "GET /v1/messages/{id}", s.Name(), "the span is named by the route template")
	}
	assert.NotEqual(t, "4bf92f3577b34da6a3ce929d0e0e4736", spans[0].SpanContext().TraceID().String(),
		"a public endpoint starts a new trace")
	require.Len(t, spans[0].Links(), 1, "and links the caller's")
	assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", spans[1].SpanContext().TraceID().String(),
		"an internal service continues the trace")
}

func TestSetHTTPRouteIgnoresPatternsWithoutPath(t *testing.T) {
	t.Parallel()
	telemetry.SetHTTPRoute(t.Context(), "")           // no labeler, no path: nothing happens
	telemetry.SetHTTPRoute(t.Context(), "GET /x/{y}") // no labeler: nothing happens
}

type usageServer struct {
	corev1connect.UnimplementedUsageServiceHandler
}

func TestConnectInterceptorsRecordRPCMetrics(t *testing.T) {
	t.Parallel()
	provider := newProvider(t)
	server, err := provider.ConnectServerInterceptor()
	require.NoError(t, err)
	client, err := provider.ConnectClientInterceptor()
	require.NoError(t, err)
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewUsageServiceHandler(usageServer{}, connect.WithInterceptors(server)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := corev1connect.NewUsageServiceClient(srv.Client(), srv.URL, connect.WithInterceptors(client))
	_, err = c.GetUsage(t.Context(), connect.NewRequest(&corev1.GetUsageRequest{}))
	require.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))

	body := scrape(t, provider.MetricsHandler())
	serverLines := strings.Join(series(body, "rpc_server_call_duration_seconds_bucket"), "\n")
	assert.Contains(t, serverLines, `rpc_method="concord.core.v1.UsageService/GetUsage"`)
	assert.Contains(t, serverLines, `rpc_response_status_code="UNIMPLEMENTED"`)
	assert.Contains(t, serverLines, `le="0.035"`, "the 35 ms send latency SLO has a bucket")
	assert.Contains(t, serverLines, `le="0.002"`, "the 2 ms Authenticate budget of test/load/authenticate.js has a bucket")
	clientLines := strings.Join(series(body, "rpc_client_call_duration_seconds_bucket"), "\n")
	assert.Contains(t, clientLines, `le="0.035"`, "client RPC durations use the central buckets too")
	assert.NotContains(t, strings.Join(series(body, "rpc_"), "\n"), "peer", "peer addresses are dropped")
}
