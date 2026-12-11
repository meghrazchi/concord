package orgcleanup

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Outcomes of concord_inbox_org_cleanups_total: a closed set.
const (
	outcomeCompleted = "completed"
	outcomeFailed    = "failed"
)

func outcomeAttribute(outcome string) metric.AddOption {
	return metric.WithAttributes(attribute.String("outcome", outcome))
}

type metrics struct {
	cleanups metric.Int64Counter
	errors   metric.Int64Counter
}

func newMetrics(meter metric.Meter, lag func() time.Duration) (metrics, error) {
	var instruments metrics
	var errs [3]error
	instruments.cleanups, errs[0] = meter.Int64Counter("concord_inbox_org_cleanups_total",
		metric.WithDescription("Purged organizations whose external data was removed (completed) or whose cleanup failed and stays pending (failed)."))
	instruments.errors, errs[1] = meter.Int64Counter("concord_inbox_org_cleanup_errors_total",
		metric.WithDescription("Purged-organization cleanup failures, by step and error class."))
	_, errs[2] = meter.Float64ObservableGauge("concord_inbox_org_cleanup_lag_seconds",
		metric.WithDescription("Seconds since the last purged-organization cleanup pass without a failure."), metric.WithUnit("s"),
		metric.WithFloat64Callback(func(_ context.Context, o metric.Float64Observer) error {
			o.Observe(lag().Seconds())
			return nil
		}))
	return instruments, errors.Join(errs[:]...)
}

func (m metrics) recordError(ctx context.Context, step string, err error) {
	m.errors.Add(ctx, 1, metric.WithAttributes(attribute.String("step", step), attribute.String("error_class", errorClass(err))))
}
