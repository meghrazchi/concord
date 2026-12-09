package usage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Defaults of AggregatorConfig.
const (
	DefaultInterval  = time.Minute
	DefaultBatchSize = 1000
)

// AggregatorConfig tunes the aggregator. Zero fields take the defaults.
type AggregatorConfig struct {
	// Interval is the idle wait between passes, and so the usual lag of the
	// usage record behind the ledger.
	Interval time.Duration
	// BatchSize bounds the messages and the events of one pass (each); at
	// most ports.MaxMeterBatch.
	BatchSize int
}

// WithDefaults fills zero fields with the defaults.
func (c AggregatorConfig) WithDefaults() AggregatorConfig {
	if c.Interval == 0 {
		c.Interval = DefaultInterval
	}
	if c.BatchSize == 0 {
		c.BatchSize = DefaultBatchSize
	}
	return c
}

// Validate checks a configuration after WithDefaults. Errors name the
// field.
func (c AggregatorConfig) Validate() error {
	var errs []error
	if c.Interval < time.Second {
		errs = append(errs, model.Invalid("interval", "must be at least 1s"))
	}
	if c.BatchSize < 1 || c.BatchSize > ports.MaxMeterBatch {
		errs = append(errs, model.Invalid("batch_size", fmt.Sprintf("must be between 1 and %d", ports.MaxMeterBatch)))
	}
	return errors.Join(errs...)
}

// AggregatorDeps are the aggregator's dependencies; Logger and Meter are
// optional.
type AggregatorDeps struct {
	// Usage meters the ledger.
	Usage ports.UsageStore
	// Clock stamps metered rows.
	Clock ports.Clock
	// Logger receives failures (nil discards them).
	Logger *slog.Logger
	// Meter records metering metrics (nil records nothing). No metric has
	// an organization label.
	Meter metric.Meter
}

// Aggregator rolls the message ledger up into the usage record. It runs in
// every Mail Core replica: each pass meters a batch through
// ports.UsageStore.MeterUsage, which counts every message and event exactly
// once however many replicas run it at once, and passes follow each other
// at once while a backlog remains. The owner runs Run in one goroutine.
type Aggregator struct {
	usage    ports.UsageStore
	clock    ports.Clock
	log      *slog.Logger
	cfg      AggregatorConfig
	metered  metric.Int64Counter
	failures metric.Int64Counter
	duration metric.Float64Histogram
}

// NewAggregator returns an aggregator.
func NewAggregator(deps AggregatorDeps, cfg AggregatorConfig) (*Aggregator, error) {
	if deps.Usage == nil || deps.Clock == nil {
		return nil, errors.New("usage: aggregator: Usage and Clock are required")
	}
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("usage: aggregator: %w", err)
	}
	log := deps.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("usage")
	}
	aggregator := &Aggregator{usage: deps.Usage, clock: deps.Clock, log: log, cfg: cfg}
	var err error
	if aggregator.metered, err = meter.Int64Counter("concord_usage_metered_total",
		metric.WithDescription("Ledger rows rolled up into the usage record, by kind (message, event)."),
		metric.WithUnit("{row}")); err != nil {
		return nil, fmt.Errorf("usage: metric: %w", err)
	}
	if aggregator.failures, err = meter.Int64Counter("concord_usage_meter_failures_total",
		metric.WithDescription("Metering passes that failed."), metric.WithUnit("{pass}")); err != nil {
		return nil, fmt.Errorf("usage: metric: %w", err)
	}
	if aggregator.duration, err = meter.Float64Histogram("concord_usage_meter_duration_seconds",
		metric.WithDescription("Duration of one metering pass."), metric.WithUnit("s")); err != nil {
		return nil, fmt.Errorf("usage: metric: %w", err)
	}
	return aggregator, nil
}

// Config returns the effective configuration.
func (a *Aggregator) Config() AggregatorConfig { return a.cfg }

// Run meters until ctx ends, then returns nil after the pass in flight.
func (a *Aggregator) Run(ctx context.Context) error {
	timer := time.NewTimer(a.cfg.Interval)
	defer timer.Stop()
	for {
		r, err := a.RunOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			a.log.WarnContext(ctx, "usage metering failed", "error", err)
		}
		if err == nil && (r.Messages == a.cfg.BatchSize || r.Events == a.cfg.BatchSize) {
			continue // a backlog remains
		}
		timer.Reset(a.cfg.Interval)
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
	}
}

// RunOnce runs one metering pass.
func (a *Aggregator) RunOnce(ctx context.Context) (model.MeterResult, error) {
	start := time.Now()
	r, err := a.usage.MeterUsage(ctx, a.clock.Now(), a.cfg.BatchSize)
	a.duration.Record(ctx, time.Since(start).Seconds())
	if err != nil {
		a.failures.Add(ctx, 1)
		return model.MeterResult{}, fmt.Errorf("usage: meter: %w", err)
	}
	a.metered.Add(ctx, int64(r.Messages), metric.WithAttributes(attribute.String("kind", "message")))
	a.metered.Add(ctx, int64(r.Events), metric.WithAttributes(attribute.String("kind", "event")))
	return r, nil
}
