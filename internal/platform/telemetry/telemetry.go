// Package telemetry sets up OpenTelemetry tracing and metrics for a Concord
// binary.
//
// Traces and metrics are exported over OTLP (gRPC or HTTP) only when an
// endpoint is configured; otherwise tracing is a no-op. Metrics are always
// collected in-process and exposed in Prometheus text format by
// MetricsHandler for the admin /metrics endpoint. Propagation uses W3C Trace
// Context and Baggage.
//
// Every meter provider uses View: central histogram buckets by unit and the
// metric attribute policy (DeniedAttribute). HTTPHandler and
// ConnectServerInterceptor instrument servers with the OpenTelemetry
// semantic conventions.
//
// Setup does not modify OpenTelemetry globals; call InstallGlobals once in
// main so that instrumentation libraries (otelhttp, otelconnect, otelpgx) pick
// the providers up.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// Protocol selects the OTLP transport.
type Protocol string

// Supported protocols.
const (
	ProtocolGRPC Protocol = "grpc"
	ProtocolHTTP Protocol = "http/protobuf"
)

// Config configures Setup.
type Config struct {
	// ServiceName, ServiceVersion and Environment become resource attributes.
	ServiceName    string
	ServiceVersion string
	Environment    string
	// Endpoint enables OTLP export when non-empty: host:port for gRPC, an
	// http(s) URL for HTTP.
	Endpoint string
	// Protocol is the OTLP transport; empty means gRPC.
	Protocol Protocol
	// Insecure disables TLS to the collector (gRPC only; HTTP follows the URL
	// scheme).
	Insecure bool
	// MetricInterval is the OTLP metric push interval; zero means 30s.
	MetricInterval time.Duration
	// SampleRatio is the parent-based trace sampling ratio in [0,1]; zero
	// means 1 (sample everything; the collector does tail sampling).
	SampleRatio float64
}

// Provider holds the configured providers. It is safe for concurrent use.
type Provider struct {
	serviceName    string
	tracerProvider trace.TracerProvider
	sdkMeters      *sdkmetric.MeterProvider
	meterProvider  metric.MeterProvider // sdkMeters with the central buckets
	propagator     propagation.TextMapPropagator
	registry       *prometheus.Registry
	shutdowns      []func(context.Context) error
}

// ErrInvalidConfig is returned for an unusable Config.
var ErrInvalidConfig = errors.New("telemetry: invalid config")

// Setup builds tracer and meter providers. The returned Provider must be shut
// down with Shutdown to flush buffered telemetry.
func Setup(ctx context.Context, cfg Config) (*Provider, error) {
	if cfg.ServiceName == "" {
		return nil, fmt.Errorf("%w: service name is required", ErrInvalidConfig)
	}
	if cfg.SampleRatio < 0 || cfg.SampleRatio > 1 {
		return nil, fmt.Errorf("%w: sample ratio must be within [0,1]", ErrInvalidConfig)
	}
	res := resource.NewWithAttributes(semconv.SchemaURL,
		semconv.ServiceName(cfg.ServiceName),
		semconv.ServiceVersion(cfg.ServiceVersion),
		semconv.DeploymentEnvironmentNameKey.String(cfg.Environment),
	)

	provider := &Provider{
		serviceName:    cfg.ServiceName,
		tracerProvider: noop.NewTracerProvider(),
		propagator:     propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}),
		registry:       prometheus.NewRegistry(),
	}
	provider.registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	promReader, err := otelprom.New(otelprom.WithRegisterer(provider.registry), otelprom.WithoutScopeInfo())
	if err != nil {
		return nil, fmt.Errorf("telemetry: prometheus exporter: %w", err)
	}
	metricOpts := []sdkmetric.Option{
		sdkmetric.WithResource(res), sdkmetric.WithReader(promReader), sdkmetric.WithView(View),
	}

	if cfg.Endpoint != "" {
		traceExp, metricExp, err := newExporters(ctx, cfg)
		if err != nil {
			return nil, err
		}
		ratio := cfg.SampleRatio
		if ratio == 0 {
			ratio = 1
		}
		tp := sdktrace.NewTracerProvider(
			sdktrace.WithResource(res),
			sdktrace.WithBatcher(traceExp),
			sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))),
		)
		provider.tracerProvider = tp
		provider.shutdowns = append(provider.shutdowns, tp.Shutdown)

		interval := cfg.MetricInterval
		if interval <= 0 {
			interval = 30 * time.Second
		}
		metricOpts = append(metricOpts, sdkmetric.WithReader(
			sdkmetric.NewPeriodicReader(metricExp, sdkmetric.WithInterval(interval))))
	}

	provider.sdkMeters = sdkmetric.NewMeterProvider(metricOpts...)
	provider.meterProvider = WithCentralBuckets(provider.sdkMeters)
	provider.shutdowns = append(provider.shutdowns, provider.sdkMeters.Shutdown)
	return provider, nil
}

func newExporters(ctx context.Context, cfg Config) (sdktrace.SpanExporter, sdkmetric.Exporter, error) {
	switch cfg.Protocol {
	case ProtocolGRPC, "":
		topts := []otlptracegrpc.Option{otlptracegrpc.WithEndpoint(cfg.Endpoint)}
		mopts := []otlpmetricgrpc.Option{otlpmetricgrpc.WithEndpoint(cfg.Endpoint)}
		if cfg.Insecure {
			topts = append(topts, otlptracegrpc.WithInsecure())
			mopts = append(mopts, otlpmetricgrpc.WithInsecure())
		}
		te, err := otlptracegrpc.New(ctx, topts...)
		if err != nil {
			return nil, nil, fmt.Errorf("telemetry: otlp trace exporter: %w", err)
		}
		me, err := otlpmetricgrpc.New(ctx, mopts...)
		if err != nil {
			return nil, nil, fmt.Errorf("telemetry: otlp metric exporter: %w", err)
		}
		return te, me, nil
	case ProtocolHTTP:
		te, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(joinURL(cfg.Endpoint, "/v1/traces")))
		if err != nil {
			return nil, nil, fmt.Errorf("telemetry: otlp trace exporter: %w", err)
		}
		me, err := otlpmetrichttp.New(ctx, otlpmetrichttp.WithEndpointURL(joinURL(cfg.Endpoint, "/v1/metrics")))
		if err != nil {
			return nil, nil, fmt.Errorf("telemetry: otlp metric exporter: %w", err)
		}
		return te, me, nil
	default:
		return nil, nil, fmt.Errorf("%w: unknown protocol %q", ErrInvalidConfig, cfg.Protocol)
	}
}

func joinURL(base, path string) string {
	for base != "" && base[len(base)-1] == '/' {
		base = base[:len(base)-1]
	}
	return base + path
}

// TracerProvider returns the tracer provider (a no-op provider when OTLP
// export is disabled).
func (p *Provider) TracerProvider() trace.TracerProvider { return p.tracerProvider }

// MeterProvider returns the meter provider.
func (p *Provider) MeterProvider() metric.MeterProvider { return p.meterProvider }

// Propagator returns the W3C trace-context + baggage propagator.
func (p *Provider) Propagator() propagation.TextMapPropagator { return p.propagator }

// Tracer is a shortcut for TracerProvider().Tracer(name).
func (p *Provider) Tracer(name string) trace.Tracer { return p.tracerProvider.Tracer(name) }

// Meter is a shortcut for MeterProvider().Meter(name).
func (p *Provider) Meter(name string) metric.Meter { return p.meterProvider.Meter(name) }

// MetricsHandler serves the collected metrics in Prometheus text format.
func (p *Provider) MetricsHandler() http.Handler {
	return promhttp.HandlerFor(p.registry, promhttp.HandlerOpts{})
}

// InstallGlobals registers the providers and propagator as OpenTelemetry
// globals so third-party instrumentation uses them.
func (p *Provider) InstallGlobals() {
	otel.SetTracerProvider(p.tracerProvider)
	otel.SetMeterProvider(p.meterProvider)
	otel.SetTextMapPropagator(p.propagator)
}

// Shutdown flushes and stops every provider. It honors ctx's deadline and
// returns the joined errors. Calling it more than once is safe.
func (p *Provider) Shutdown(ctx context.Context) error {
	var errs []error
	for _, fn := range p.shutdowns {
		if err := fn(ctx); err != nil && !errors.Is(err, sdkmetric.ErrReaderShutdown) {
			errs = append(errs, err)
		}
	}
	p.shutdowns = nil
	if len(errs) > 0 {
		return fmt.Errorf("telemetry: shutdown: %w", errors.Join(errs...))
	}
	return nil
}
