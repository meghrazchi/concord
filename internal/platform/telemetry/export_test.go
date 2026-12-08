package telemetry

import (
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/trace"
)

// NewForTest returns a Provider recording spans with tp (Setup only records
// spans when an OTLP endpoint is configured).
func NewForTest(tp trace.TracerProvider) *Provider {
	sdk := sdkmetric.NewMeterProvider(sdkmetric.WithView(View))
	return &Provider{
		serviceName: "concord-test", tracerProvider: tp, sdkMeters: sdk, meterProvider: WithCentralBuckets(sdk),
		propagator: propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}),
		registry:   prometheus.NewRegistry(),
	}
}
