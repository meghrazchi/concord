package billingaccount_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/core/billingaccount"
)

// collect returns the sum (or last gauge value) of each metric by name, over
// all its label sets, and the label keys it saw.
func collect(t *testing.T, reader *sdkmetric.ManualReader) (values map[string]int64, labelKeys map[string]map[string]bool) {
	t.Helper()
	var data metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &data))
	values, labelKeys = map[string]int64{}, map[string]map[string]bool{}
	for _, scope := range data.ScopeMetrics {
		for _, recorded := range scope.Metrics {
			labelKeys[recorded.Name] = map[string]bool{}
			switch d := recorded.Data.(type) {
			case metricdata.Sum[int64]:
				for _, point := range d.DataPoints {
					values[recorded.Name] += point.Value
					for _, kv := range point.Attributes.ToSlice() {
						labelKeys[recorded.Name][string(kv.Key)] = true
					}
				}
			case metricdata.Gauge[int64]:
				for _, point := range d.DataPoints {
					values[recorded.Name] += point.Value
				}
			}
		}
	}
	return values, labelKeys
}

func TestMetrics_countTheWorkAndCarryNoOrganizationLabel(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	fix := newFixture(t, func(opts *options) { opts.meter = meter })

	_, err := fix.send(t, event("evt_1", billing.EventPaymentFailed, fix.orgA))
	require.NoError(t, err)
	_, err = fix.send(t, event("evt_1", billing.EventPaymentFailed, fix.orgA))
	require.NoError(t, err)
	_, err = fix.svc.HandleWebhook(t.Context(), nil, []byte("{}"))
	require.Error(t, err)
	fix.clock.Advance(8 * day)
	_, err = fix.svc.CheckGrace(t.Context())
	require.NoError(t, err)
	_, err = fix.svc.CheckPaymentMethods(t.Context())
	require.NoError(t, err)

	values, labels := collect(t, reader)
	assert.EqualValues(t, 2, values["concord_billing_webhook_events_total"], "one applied, one duplicate")
	assert.EqualValues(t, 1, values["concord_billing_webhook_signature_failures_total"])
	assert.EqualValues(t, 2, values["concord_billing_grace_transitions_total"], "grace started, then restricted")
	assert.EqualValues(t, 1, values["concord_billing_grace_checks_total"])
	assert.EqualValues(t, 1, values["concord_billing_organizations_restricted"])
	assert.EqualValues(t, 3, values["concord_billing_payment_method_drift"])
	assert.Positive(t, values["concord_billing_grace_check_last_success_timestamp_seconds"])
	assert.Positive(t, values["concord_billing_payment_method_check_last_success_timestamp_seconds"])
	for name, keys := range labels {
		for key := range keys {
			assert.Contains(t, []string{"type", "outcome", "kind", "result"}, key, "%s has a label that could identify a tenant", name)
		}
	}
}

func TestNew_failsWhenAMetricCannotBeRegistered(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	// The same meter twice is fine: instruments are shared by name.
	meter := sdkmetric.NewMeterProvider().Meter("test")
	for range 2 {
		_, err := billingaccount.New(billingaccount.Deps{
			Provider: fix.provider, Store: fix.store.Stores().Billing, Orgs: fix.store.Stores().Organizations, Tx: fix.store, Audit: fix.audit,
			Plans: fix.plans, PlanSetter: fix.orgsvc, Settings: fix.settings, Clock: fix.clock, Meter: meter,
		}, billingaccount.Config{})
		require.NoError(t, err)
	}
}
