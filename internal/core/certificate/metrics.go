package certificate

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/model"
)

// metrics records the decisions and order outcomes. Labels are fixed
// enumerations: never a host, a domain or an organization.
type metrics struct {
	decisions metric.Int64Counter
	orders    metric.Int64Counter
}

func newMetrics(meter metric.Meter) (*metrics, error) {
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("certificate")
	}
	decisions, err := meter.Int64Counter("concord_certificate_decisions_total",
		metric.WithDescription("Certificate issuance decisions by result (allowed, refused) and refusal reason."))
	if err != nil {
		return nil, fmt.Errorf("certificate: metrics: %w", err)
	}
	orders, err := meter.Int64Counter("concord_certificate_orders_total",
		metric.WithDescription("Certificate order steps by outcome (granted, not_authorized, lease_held, backoff, rate_limited, not_needed, issued, failed) and failure class."))
	if err != nil {
		return nil, fmt.Errorf("certificate: metrics: %w", err)
	}
	return &metrics{decisions: decisions, orders: orders}, nil
}

func (m *metrics) decision(ctx context.Context, d model.CertificateDecision) {
	result, why := "allowed", "none"
	if !d.Allowed {
		result, why = "refused", string(d.Refusal)
	}
	m.decisions.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result), attribute.String("refusal", why)))
}

func (m *metrics) order(ctx context.Context, outcome, failure string) {
	if failure == "" {
		failure = "none"
	}
	m.orders.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome), attribute.String("failure", failure)))
}
