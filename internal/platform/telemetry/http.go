package telemetry

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
)

// operationalPaths are not request traffic: probes and scrapes would only
// dilute the request metrics (they are served on the admin port; this
// guards a public handler that serves them too).
var operationalPaths = map[string]bool{
	"/livez": true, "/readyz": true, "/healthz": true, "/metrics": true,
}

// HTTPOptions configures HTTPHandler.
type HTTPOptions struct {
	// TrustTraceContext continues the caller's trace (internal services
	// behind the mesh). Public endpoints leave it false: an incoming
	// traceparent then only becomes a span link, so the internet cannot
	// choose trace IDs or sampling decisions.
	TrustTraceContext bool
}

// HTTPHandler instruments a service's public handler with the
// OpenTelemetry HTTP server semantic conventions: a server span per request
// and the http.server.request.duration histogram (exported as
// http_server_request_duration_seconds, the Argo Rollouts canary gates and
// the request SLOs read it) plus request and response body sizes.
//
// Labels stay bounded: the server address is the service name, never the
// Host header; the route is the ServeMux pattern (http.route) or the one a
// handler records with SetHTTPRoute, never the raw path; unknown methods
// become _OTHER; and the View drops server.port, client addresses and
// every other key DeniedAttribute refuses. Health and metrics paths are not
// measured.
func (p *Provider) HTTPHandler(next http.Handler, opts HTTPOptions) http.Handler {
	o := []otelhttp.Option{
		otelhttp.WithServerName(p.serviceName),
		otelhttp.WithTracerProvider(p.tracerProvider),
		otelhttp.WithMeterProvider(p.meterProvider),
		otelhttp.WithPropagators(p.propagator),
		otelhttp.WithFilter(func(r *http.Request) bool { return !operationalPaths[r.URL.Path] }),
	}
	if !opts.TrustTraceContext {
		o = append(o, otelhttp.WithPublicEndpointFn(func(*http.Request) bool { return true }))
	}
	return otelhttp.NewHandler(next, p.serviceName, o...)
}

// SetHTTPRoute records the route template that served the request of ctx,
// a ServeMux pattern such as "GET /v1/messages/{id}" (the method and any
// host are dropped). HTTPHandler reads Request.Pattern itself when its
// handler is the mux; a handler that reaches its mux through middleware
// that copies the request (r.WithContext) calls this instead, or the
// request is measured without a route.
func SetHTTPRoute(ctx context.Context, pattern string) {
	i := strings.IndexByte(pattern, '/')
	if i < 0 {
		return
	}
	route := pattern[i:]
	if l, ok := otelhttp.LabelerFromContext(ctx); ok {
		l.Add(semconv.HTTPRoute(route))
	}
	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		method, _, _ := strings.Cut(pattern, " ")
		if method != "" && !strings.Contains(method, "/") {
			span.SetName(method + " " + route)
		}
		span.SetAttributes(semconv.HTTPRoute(route))
	}
}

// ConnectServerInterceptor returns the ConnectRPC server interceptor:
// spans and the rpc.server.call.duration histogram in seconds (exported as
// rpc_server_call_duration_seconds) by rpc.system.name, rpc.method
// ("package.Service/Method"), rpc.response.status_code ("OK" or the upper
// case Connect code) and error.type. Callers are services inside the mesh,
// so their trace context is continued; peer addresses are not recorded
// (otelconnect leaves them out unless asked).
func (p *Provider) ConnectServerInterceptor() (connect.Interceptor, error) {
	i, err := otelconnect.NewInterceptor(
		otelconnect.WithTracerProvider(p.tracerProvider),
		otelconnect.WithMeterProvider(p.meterProvider),
		otelconnect.WithPropagator(p.propagator),
		otelconnect.WithTrustRemote(),
		rpcDurationBuckets(),
	)
	if err != nil {
		return nil, fmt.Errorf("telemetry: connect server interceptor: %w", err)
	}
	return i, nil
}

// ConnectClientInterceptor returns the ConnectRPC client interceptor
// (spans, trace propagation and the rpc.client.call.duration histogram)
// of an adapter calling the Mail Core.
func (p *Provider) ConnectClientInterceptor() (connect.Interceptor, error) {
	i, err := otelconnect.NewInterceptor(
		otelconnect.WithTracerProvider(p.tracerProvider),
		otelconnect.WithMeterProvider(p.meterProvider),
		otelconnect.WithPropagator(p.propagator),
		rpcDurationBuckets(),
	)
	if err != nil {
		return nil, fmt.Errorf("telemetry: connect client interceptor: %w", err)
	}
	return i, nil
}

// rpcDurationBuckets gives the RPC duration histograms the central duration
// buckets. otelconnect passes the semantic-convention boundaries explicitly,
// which would win over WithCentralBuckets and have no 35 ms boundary for the
// send latency SLO.
func rpcDurationBuckets() otelconnect.Option {
	return otelconnect.WithDurationHistogramOptions(metric.WithExplicitBucketBoundaries(DurationBuckets()...))
}
