// Package ratelimit holds what every ports.RateLimiter driver shares: the
// metrics decorator. The drivers live in the subpackages memory and valkey.
package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Decisions recorded by concord_ratelimit_decisions_total.
const (
	DecisionAllowed = "allowed"
	DecisionDenied  = "denied"
	DecisionInvalid = "invalid"
	DecisionError   = "error"
)

// Instrumented records every decision of a RateLimiter. Labels are the
// driver name and the decision only: never the key, which names a tenant.
type Instrumented struct {
	next      ports.RateLimiter
	driver    attribute.KeyValue
	decisions metric.Int64Counter
	duration  metric.Float64Histogram
}

var _ ports.RateLimiter = (*Instrumented)(nil)

// Instrument wraps next with metrics on meter (nil records nothing).
func Instrument(next ports.RateLimiter, driver string, meter metric.Meter) (*Instrumented, error) {
	if next == nil {
		return nil, errors.New("ratelimit: a limiter is required")
	}
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("ratelimit")
	}
	decisions, err := meter.Int64Counter("concord_ratelimit_decisions_total",
		metric.WithDescription("Rate-limit checks by driver and decision (allowed, denied, invalid, error)."))
	if err != nil {
		return nil, fmt.Errorf("ratelimit: metrics: %w", err)
	}
	duration, err := meter.Float64Histogram("concord_ratelimit_check_duration_seconds",
		metric.WithDescription("Duration of one rate-limit check, by driver."), metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25))
	if err != nil {
		return nil, fmt.Errorf("ratelimit: metrics: %w", err)
	}
	return &Instrumented{
		next: next, driver: attribute.String("driver", driver), decisions: decisions, duration: duration,
	}, nil
}

// Allow implements ports.RateLimiter.
func (i *Instrumented) Allow(ctx context.Context, key string, limit ports.RateLimit, n int) (ports.RateDecision, error) {
	start := time.Now()
	rateDecision, err := i.next.Allow(ctx, key, limit, n)
	i.duration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(i.driver))
	decision := DecisionDenied
	switch {
	case errors.Is(err, model.ErrInvalid):
		decision = DecisionInvalid
	case err != nil:
		decision = DecisionError
	case rateDecision.Allowed:
		decision = DecisionAllowed
	}
	i.decisions.Add(ctx, 1, metric.WithAttributes(i.driver, attribute.String("decision", decision)))
	return rateDecision, err //nolint:wrapcheck // a transparent decorator
}
