package schedule

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/model"
)

// metrics records claims, runs, rejected stale leases and how late runs
// start. Labels are fixed enumerations: never an organization, schedule or
// address.
type metrics struct {
	claims metric.Int64Counter
	runs   metric.Int64Counter
	stale  metric.Int64Counter
	lag    metric.Float64Histogram
}

func newMetrics(meter metric.Meter) (metrics, error) {
	claims, err := meter.Int64Counter("concord_core_schedule_claims_total",
		metric.WithDescription("Schedules leased to concord-scheduler."))
	if err != nil {
		return metrics{}, fmt.Errorf("schedule: metrics: %w", err)
	}
	runs, err := meter.Int64Counter("concord_core_schedule_runs_total",
		metric.WithDescription("Finished schedule runs by kind and outcome (sent, partial, failed, abandoned)."))
	if err != nil {
		return metrics{}, fmt.Errorf("schedule: metrics: %w", err)
	}
	stale, err := meter.Int64Counter("concord_core_schedule_stale_lease_total",
		metric.WithDescription("Calls rejected because their lease epoch was stale, by operation (execute, renew, complete, lock)."))
	if err != nil {
		return metrics{}, fmt.Errorf("schedule: metrics: %w", err)
	}
	lag, err := meter.Float64Histogram("concord_core_schedule_start_lag_seconds",
		metric.WithDescription("Seconds between a schedule's due time and the start of its run."), metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(1, 5, 15, 30, 60, 120, 300, 900, 3600))
	if err != nil {
		return metrics{}, fmt.Errorf("schedule: metrics: %w", err)
	}
	return metrics{claims: claims, runs: runs, stale: stale, lag: lag}, nil
}

func (m metrics) claimed(ctx context.Context, count int) {
	if count > 0 {
		m.claims.Add(ctx, int64(count))
	}
}

func (m metrics) ran(ctx context.Context, kind model.ScheduleKind, outcome model.ScheduleRunOutcome) {
	m.runs.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", string(kind)), attribute.String("outcome", string(outcome))))
}

func (m metrics) rejectedStale(ctx context.Context, operation string) {
	m.stale.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", operation)))
}

func (m metrics) started(ctx context.Context, lag time.Duration) {
	m.lag.Record(ctx, max(lag, 0).Seconds())
}
