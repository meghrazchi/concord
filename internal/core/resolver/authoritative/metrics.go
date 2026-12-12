package authoritative

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

// Outcomes of one nameserver query (the "outcome" attribute).
const (
	outcomeAnswered     = "answered"
	outcomeTimeout      = "timeout"
	outcomeBadResponse  = "bad_response" // spoofed, malformed or oversized
	outcomeNetworkError = "network_error"
	outcomeBlocked      = "blocked" // the address is not public
	outcomeBudget       = "budget"
)

// Bounds that cut a lookup short (the "limit" attribute).
const (
	limitBudget      = "query_budget"
	limitCNAMEChain  = "cname_chain"
	limitCNAMELoop   = "cname_loop"
	limitNameservers = "nameservers"
)

// metrics are the driver's instruments. Attributes are bounded enumerations;
// domain names, nameserver hosts and addresses are never attributes
// (cardinality, privacy).
type metrics struct {
	queriesTotal metric.Int64Counter
	duration     metric.Float64Histogram
	inconsistent metric.Int64Counter
	allFailed    metric.Int64Counter
	partial      metric.Int64Counter
	limitsHit    metric.Int64Counter
}

func newMetrics(meter metric.Meter) (*metrics, error) {
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("authoritative")
	}
	var set metrics
	var errs [6]error
	set.queriesTotal, errs[0] = meter.Int64Counter("concord_dns_authoritative_queries_total",
		metric.WithDescription("Queries to authoritative nameservers, by outcome (answered, timeout, bad_response, network_error, blocked, budget)."))
	set.duration, errs[1] = meter.Float64Histogram("concord_dns_authoritative_query_duration_seconds",
		metric.WithDescription("Duration of one query to an authoritative nameserver, by outcome."), metric.WithUnit("s"))
	set.inconsistent, errs[2] = meter.Int64Counter("concord_dns_authoritative_inconsistent_total",
		metric.WithDescription("Lookups where the authoritative nameservers of a zone gave different answers."))
	set.allFailed, errs[3] = meter.Int64Counter("concord_dns_authoritative_all_failed_total",
		metric.WithDescription("Lookups where no authoritative nameserver of the zone could answer."))
	set.partial, errs[4] = meter.Int64Counter("concord_dns_authoritative_partial_total",
		metric.WithDescription("Lookups answered by only some of the zone's nameservers (the others failed)."))
	set.limitsHit, errs[5] = meter.Int64Counter("concord_dns_authoritative_limit_total",
		metric.WithDescription("Lookups cut short by a bound, by limit (query_budget, cname_chain, cname_loop, nameservers)."))
	for _, err := range errs {
		if err != nil {
			return nil, fmt.Errorf("authoritative: metrics: %w", err)
		}
	}
	return &set, nil
}

// queries records one query; duration 0 records the count only.
func (m *metrics) queries(ctx context.Context, outcome string, duration time.Duration) {
	attrs := metric.WithAttributes(attribute.String("outcome", outcome))
	m.queriesTotal.Add(ctx, 1, attrs)
	if duration > 0 {
		m.duration.Record(ctx, duration.Seconds(), attrs)
	}
}

func (m *metrics) limit(ctx context.Context, which string) {
	m.limitsHit.Add(ctx, 1, metric.WithAttributes(attribute.String("limit", which)))
}
