package lifecycle

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Outcomes of concord_inbox_lifecycle_requests_total: a closed set.
const (
	outcomeCompleted = "completed"
	outcomeFailed    = "failed"
	outcomeExpired   = "expired"
	// outcomeRetry: the work was not finished and stays pending.
	outcomeRetry = "retry"
)

// Kinds of request, as metric label values.
const (
	kindErase  = "erase"
	kindExport = "export"
)

type metrics struct {
	purged   metric.Int64Counter
	requests metric.Int64Counter
	errors   metric.Int64Counter
}

func newMetrics(meter metric.Meter, lag func() time.Duration) (metrics, error) {
	var instruments metrics
	var errs [4]error
	instruments.purged, errs[0] = meter.Int64Counter("concord_inbox_retention_purged_messages_total",
		metric.WithDescription("Messages destroyed by the retention purge and by erase requests."))
	instruments.requests, errs[1] = meter.Int64Counter("concord_inbox_lifecycle_requests_total",
		metric.WithDescription("Mailbox erase and export requests handled, by kind and outcome (completed, failed, expired, retry)."))
	instruments.errors, errs[2] = meter.Int64Counter("concord_inbox_lifecycle_errors_total",
		metric.WithDescription("Mailbox lifecycle failures, by operation and error class."))
	_, errs[3] = meter.Float64ObservableGauge("concord_inbox_lifecycle_lag_seconds",
		metric.WithDescription("Seconds since the last mailbox lifecycle pass without a failure."), metric.WithUnit("s"),
		metric.WithFloat64Callback(func(_ context.Context, o metric.Float64Observer) error {
			o.Observe(lag().Seconds())
			return nil
		}))
	return instruments, errors.Join(errs[:]...)
}

func (m metrics) recordRequest(ctx context.Context, kind, outcome string) {
	m.requests.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", kind), attribute.String("outcome", outcome)))
}

func (m metrics) recordError(ctx context.Context, operation string, err error) {
	m.errors.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", operation), attribute.String("error_class", errorClass(err))))
}
