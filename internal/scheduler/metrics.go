package scheduler

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// metrics records what the scheduler does. Attributes are fixed
// enumerations: never an organization, a schedule or an address.
type metrics struct {
	polls  metric.Int64Counter
	claims metric.Int64Counter
	runs   metric.Int64Counter
	stale  metric.Int64Counter
	lag    metric.Float64Histogram
	active metric.Int64UpDownCounter
}

func newMetrics(meter metric.Meter) (metrics, error) {
	polls, err := meter.Int64Counter("concord_scheduler_polls_total",
		metric.WithDescription("Claim calls to the Mail Core by result (ok, error)."))
	if err != nil {
		return metrics{}, fmt.Errorf("scheduler: metrics: %w", err)
	}
	claims, err := meter.Int64Counter("concord_scheduler_claims_total",
		metric.WithDescription("Schedules leased from the Mail Core."))
	if err != nil {
		return metrics{}, fmt.Errorf("scheduler: metrics: %w", err)
	}
	runs, err := meter.Int64Counter("concord_scheduler_runs_total",
		metric.WithDescription("Finished runs by outcome (sent, partial, failed, abandoned, error, stale)."))
	if err != nil {
		return metrics{}, fmt.Errorf("scheduler: metrics: %w", err)
	}
	stale, err := meter.Int64Counter("concord_scheduler_stale_lease_total",
		metric.WithDescription("Calls the Mail Core rejected as LEASE_STALE, by operation (execute, renew)."))
	if err != nil {
		return metrics{}, fmt.Errorf("scheduler: metrics: %w", err)
	}
	lag, err := meter.Float64Histogram("concord_scheduler_start_lag_seconds",
		metric.WithDescription("Seconds between the due time of a schedule and the start of its run."), metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(1, 5, 15, 30, 60, 120, 300, 900, 3600))
	if err != nil {
		return metrics{}, fmt.Errorf("scheduler: metrics: %w", err)
	}
	active, err := meter.Int64UpDownCounter("concord_scheduler_runs_active",
		metric.WithDescription("Runs in flight in this replica."))
	if err != nil {
		return metrics{}, fmt.Errorf("scheduler: metrics: %w", err)
	}
	return metrics{polls: polls, claims: claims, runs: runs, stale: stale, lag: lag, active: active}, nil
}

func (m metrics) polled(ctx context.Context, result string) {
	m.polls.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
}

func (m metrics) ran(ctx context.Context, outcome string) {
	m.runs.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

func (m metrics) rejectedStale(ctx context.Context, operation string) {
	m.stale.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", operation)))
}

func (m metrics) started(ctx context.Context, lag time.Duration) {
	m.lag.Record(ctx, max(lag, 0).Seconds())
}
