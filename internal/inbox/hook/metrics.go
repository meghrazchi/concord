package hook

import (
	"errors"

	"go.opentelemetry.io/otel/metric"
)

// metrics are the hook's instruments. Labels are closed sets.
type metrics struct {
	verdicts metric.Int64Counter
	routes   metric.Int64Counter
	routeDur metric.Float64Histogram
	reports  metric.Int64Counter
}

func newMetrics(meter metric.Meter) (metrics, error) {
	var m metrics
	var errs [4]error
	m.verdicts, errs[0] = meter.Int64Counter("concord_inbox_hook_verdicts_total",
		metric.WithDescription("MTA hook answers, by stage, verdict and reason."))
	m.routes, errs[1] = meter.Int64Counter("concord_inbox_route_deliveries_total",
		metric.WithDescription("Inbound route webhook deliveries, by outcome."))
	m.routeDur, errs[2] = meter.Float64Histogram("concord_inbox_route_delivery_duration_seconds",
		metric.WithDescription("Time to post one inbound route event."), metric.WithUnit("s"))
	m.reports, errs[3] = meter.Int64Counter("concord_inbox_reports_forwarded_total",
		metric.WithDescription("DMARC and TLS reports forwarded to the core, by kind and outcome."))
	return m, errors.Join(errs[:]...)
}
