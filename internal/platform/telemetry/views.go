package telemetry

import (
	"slices"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// Histogram bucket boundaries are set here, once, by unit, for every
// histogram of every binary: the SDK's default boundaries (0, 5, 10, 25, …,
// 10000) suit milliseconds, so a duration in seconds would land in the
// first two buckets and no second-scale SLO (send p99 < 35 ms, transactional
// handoff < 1 s) could be measured. An instrument declares its unit
// (metric.WithUnit("s"), "ms" or "By") and WithCentralBuckets gives it these
// boundaries, including third-party instruments (otelconnect) that the code
// cannot pass boundaries to. An instrument that needs other boundaries (a
// sub-millisecond check, semantic-convention advice) passes its own
// metric.WithExplicitBucketBoundaries, which win; a histogram of any other
// unit must pass its own (TestInstrumentsFollowTheMetricRules enforces it).
//
// The rule checker (deploy/observability/tools/rulecheck, LoadCentralBuckets)
// reads durationSeconds and sizeBytes from this file and derives "ms" the
// same way BucketsForUnit does, so alerts may select only buckets that exist:
// change it with BucketsForUnit.

// durationSeconds are the boundaries of duration histograms in seconds.
// They include every latency threshold an SLO, alert or load test selects
// (2 ms Authenticate, read by test/load/authenticate.js; 35 ms send latency, 45 ms search, 250 ms and 500 ms canary and API p99, 1 s and 2.5 s
// transactional end to end, 5 s handoff).
var durationSeconds = []float64{
	0.001, 0.002, 0.005, 0.01, 0.025, 0.035, 0.045, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75,
	1, 2.5, 5, 10, 30, 60, 300,
}

// sizeBytes are the boundaries of size histograms in bytes: 64 B to 64 MiB
// in powers of four (the message limit is 25 MiB).
var sizeBytes = []float64{
	64, 256, 1 << 10, 4 << 10, 16 << 10, 64 << 10, 256 << 10,
	1 << 20, 4 << 20, 16 << 20, 64 << 20,
}

// DurationBuckets returns the histogram boundaries, in seconds, of every
// duration histogram with unit "s".
func DurationBuckets() []float64 { return slices.Clone(durationSeconds) }

// SizeBuckets returns the histogram boundaries, in bytes, of every size
// histogram with unit "By".
func SizeBuckets() []float64 { return slices.Clone(sizeBytes) }

// BucketsForUnit returns the central boundaries of a histogram with the
// unit, and false for a unit that has none (the instrument must then pass
// its own).
func BucketsForUnit(unit string) ([]float64, bool) {
	switch unit {
	case "s":
		return DurationBuckets(), true
	case "ms":
		ms := DurationBuckets()
		for i := range ms {
			ms[i] *= 1000
		}
		return ms, true
	case "By":
		return SizeBuckets(), true
	}
	return nil, false
}

// WithCentralBuckets returns mp with the central bucket boundaries: every
// histogram created through it without explicit boundaries gets
// BucketsForUnit of its unit. Setup applies it; tests that build their own
// sdkmetric.MeterProvider wrap it to export what production exports.
func WithCentralBuckets(mp metric.MeterProvider) metric.MeterProvider {
	return bucketMeterProvider{MeterProvider: mp}
}

type bucketMeterProvider struct {
	metric.MeterProvider
}

func (p bucketMeterProvider) Meter(name string, opts ...metric.MeterOption) metric.Meter {
	return bucketMeter{Meter: p.MeterProvider.Meter(name, opts...)}
}

type bucketMeter struct {
	metric.Meter
}

func (m bucketMeter) Float64Histogram(name string, opts ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	cfg := metric.NewFloat64HistogramConfig(opts...)
	if b, ok := BucketsForUnit(cfg.Unit()); ok && cfg.ExplicitBucketBoundaries() == nil {
		opts = append(opts, metric.WithExplicitBucketBoundaries(b...))
	}
	return m.Meter.Float64Histogram(name, opts...) //nolint:wrapcheck // a transparent wrapper
}

func (m bucketMeter) Int64Histogram(name string, opts ...metric.Int64HistogramOption) (metric.Int64Histogram, error) {
	cfg := metric.NewInt64HistogramConfig(opts...)
	if b, ok := BucketsForUnit(cfg.Unit()); ok && cfg.ExplicitBucketBoundaries() == nil {
		opts = append(opts, metric.WithExplicitBucketBoundaries(b...))
	}
	return m.Meter.Int64Histogram(name, opts...) //nolint:wrapcheck // a transparent wrapper
}

// View is the one view of every meter provider: it removes the attributes
// that DeniedAttribute refuses (personal data, secrets, tenant identifiers
// and unbounded values), whichever library recorded them. Tests that build
// their own sdkmetric.MeterProvider pass sdkmetric.WithView(telemetry.View).
func View(inst sdkmetric.Instrument) (sdkmetric.Stream, bool) {
	return sdkmetric.Stream{
		Name: inst.Name, Description: inst.Description, Unit: inst.Unit,
		AttributeFilter: attributeFilter(inst.Name),
	}, true
}

// attributeFilter keeps the attributes the instrument may carry. The
// verdict is cached per key: the filter runs on every measurement, and an
// instrument uses a handful of keys.
func attributeFilter(instrument string) attribute.Filter {
	var (
		mu       sync.RWMutex
		verdicts = map[attribute.Key]bool{} // key -> kept
	)
	return func(kv attribute.KeyValue) bool {
		mu.RLock()
		keep, ok := verdicts[kv.Key]
		mu.RUnlock()
		if ok {
			return keep
		}
		_, denied := DeniedAttribute(instrument, string(kv.Key))
		mu.Lock()
		verdicts[kv.Key] = !denied
		mu.Unlock()
		return !denied
	}
}
