package credits

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"go.opentelemetry.io/otel/metric"
)

// observeValue is the callback of a gauge that reports an atomic value.
func observeValue(value *atomic.Int64) metric.Int64ObservableOption {
	return metric.WithInt64Callback(func(_ context.Context, observer metric.Int64Observer) error {
		observer.Observe(value.Load())
		return nil
	})
}

func (s *Service) registerMetrics(meter metric.Meter) error {
	var err error
	if s.grants, err = meter.Int64Counter("concord_credit_grants_total",
		metric.WithDescription("Gift credits granted by staff."), metric.WithUnit("{grant}")); err != nil {
		return fmt.Errorf("credits: metric: %w", err)
	}
	if s.reversals, err = meter.Int64Counter("concord_credit_reversals_total",
		metric.WithDescription("Ledger reversals by source (staff, provider)."), metric.WithUnit("{reversal}")); err != nil {
		return fmt.Errorf("credits: metric: %w", err)
	}
	if s.purchases, err = meter.Int64Counter("concord_credit_purchases_total",
		metric.WithDescription("Credit purchases from the billing provider by outcome (recorded, duplicate, currency_mismatch)."), metric.WithUnit("{purchase}")); err != nil {
		return fmt.Errorf("credits: metric: %w", err)
	}
	if s.expiries, err = meter.Int64Counter("concord_credit_expiries_total",
		metric.WithDescription("Expired gifts written to the ledger."), metric.WithUnit("{expiry}")); err != nil {
		return fmt.Errorf("credits: metric: %w", err)
	}
	if s.checks, err = meter.Int64Counter("concord_credit_checks_total",
		metric.WithDescription("Ledger passes by job (expiry, consistency) and result (ok, error)."), metric.WithUnit("{pass}")); err != nil {
		return fmt.Errorf("credits: metric: %w", err)
	}
	return s.registerGauges(meter)
}

func (s *Service) registerGauges(meter metric.Meter) error {
	errs := make([]error, 0, 5)
	for _, gauge := range []struct {
		name, description, unit string
		value                   *atomic.Int64
	}{
		{"concord_credit_ledger_mismatched_organizations", "Organizations whose last balance_after differs from the sum of their ledger, at the last check.", "{organization}", &s.mismatched},
		{"concord_credit_staff_entries_without_audit", "Staff gifts and reversals with no row in the organization's audit log, at the last check.", "{entry}", &s.missingAudit},
		{"concord_credit_ledgers", "Organizations with a credit ledger, at the last check.", "{organization}", &s.ledgersChecked},
		{"concord_credit_check_last_success_timestamp_seconds", "Unix time of the last consistency check that ended without an error; 0 before the first.", "s", &s.lastCheck},
		{"concord_credit_expiry_last_success_timestamp_seconds", "Unix time of the last expiry pass that ended without an error; 0 before the first.", "s", &s.lastExpiry},
	} {
		_, err := meter.Int64ObservableGauge(gauge.name, metric.WithDescription(gauge.description), metric.WithUnit(gauge.unit), observeValue(gauge.value))
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("credits: metric: %w", err)
	}
	return nil
}
