package porttest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func billingWindow(limit int, onlyOpen bool) model.BillingBalanceFilter {
	return model.BillingBalanceFilter{From: day0, To: day0.AddDate(0, 0, 2), OnlyOpen: onlyOpen, Limit: limit}
}

func billingBalancesOf(t *testing.T, stores ports.Stores, org model.OrgID, filter model.BillingBalanceFilter) []model.BillingBalance {
	t.Helper()
	all, err := stores.Billing.ListBillingBalances(t.Context(), filter)
	require.NoError(t, err)
	var mine []model.BillingBalance
	for _, balance := range all {
		if balance.OrgID == org {
			mine = append(mine, balance)
		}
	}
	return mine
}

func validBillingExport() model.BillingExport {
	return model.BillingExport{
		Day: day0, Metric: model.BillingMetricRecipientsAccepted, Revision: 1, Quantity: 5,
		IdempotencyKey: unique("key-"), Provider: "memory", ExportedAt: at(1),
	}
}

// RunBillingStoreSuite runs the contract of ports.BillingStore and of
// OrganizationStore.SetOrganizationPlan.
func RunBillingStoreSuite(t *testing.T, newDriver TxFactory) {
	t.Helper()
	for name, run := range map[string]func(*testing.T, TxFactory){
		"a metered day is open until it is exported": billingOpenUntilExported,
		"a revision and a key are recorded once":     billingRecordedOnce,
		"an invalid export is refused":               billingInvalidExport,
		"the filter is validated":                    billingFilterValidated,
		"balances are paged":                         billingPaged,
		"customers":                                  billingCustomers,
		"set the organization plan":                  billingSetPlan,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			run(t, newDriver)
		})
	}
}

func billingOpenUntilExported(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	fixture := newUsageFixture(t, stores)
	meterAll(t.Context(), t, stores.Usage, 100)

	open := billingBalancesOf(t, stores, fixture.org.ID, billingWindow(100, true))
	require.NotEmpty(t, open)
	first := open[0]
	assert.Positive(t, first.Usage)
	assert.Zero(t, first.Exported)
	assert.Equal(t, first.Usage, first.Open())

	export := validBillingExport()
	export.Day, export.Quantity = first.Day, first.Usage
	recorded, err := stores.Billing.RecordBillingExport(t.Context(), fixture.org.ID, export)
	require.NoError(t, err)
	assert.True(t, recorded)

	after := billingBalancesOf(t, stores, fixture.org.ID, billingWindow(100, false))
	require.NotEmpty(t, after)
	assert.Equal(t, first.Usage, after[0].Exported)
	assert.Equal(t, 1, after[0].Revisions)
	for _, balance := range billingBalancesOf(t, stores, fixture.org.ID, billingWindow(100, true)) {
		assert.NotEqual(t, first.Day, balance.Day, "an exported day is no longer open")
	}
}

func billingRecordedOnce(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	export := validBillingExport()
	recorded, err := stores.Billing.RecordBillingExport(t.Context(), org.ID, export)
	require.NoError(t, err)
	assert.True(t, recorded)

	again, err := stores.Billing.RecordBillingExport(t.Context(), org.ID, export)
	require.NoError(t, err)
	assert.False(t, again, "the same revision is a no-op")

	sameKey := export
	sameKey.Revision = 2
	again, err = stores.Billing.RecordBillingExport(t.Context(), org.ID, sameKey)
	require.NoError(t, err)
	assert.False(t, again, "the same key is a no-op")

	next := export
	next.Revision, next.IdempotencyKey = 2, unique("key-")
	recorded, err = stores.Billing.RecordBillingExport(t.Context(), org.ID, next)
	require.NoError(t, err)
	assert.True(t, recorded)
}

func billingInvalidExport(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	for name, mutate := range map[string]func(*model.BillingExport){
		"no day":      func(e *model.BillingExport) { e.Day = time.Time{} },
		"zero amount": func(e *model.BillingExport) { e.Quantity = 0 },
		"revision 0":  func(e *model.BillingExport) { e.Revision = 0 },
		"no key":      func(e *model.BillingExport) { e.IdempotencyKey = "" },
		"bad metric":  func(e *model.BillingExport) { e.Metric = "emails" },
	} {
		bad := validBillingExport()
		mutate(&bad)
		_, err := stores.Billing.RecordBillingExport(t.Context(), org.ID, bad)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
}

func billingFilterValidated(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	_, err := stores.Billing.ListBillingBalances(t.Context(), model.BillingBalanceFilter{From: day0, To: day0})
	require.ErrorIs(t, err, model.ErrInvalid, "no limit")
	_, err = stores.Billing.ListBillingBalances(t.Context(), model.BillingBalanceFilter{From: day0.AddDate(0, 0, 1), To: day0, Limit: 1})
	require.ErrorIs(t, err, model.ErrInvalid, "reversed")
}

func billingPaged(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	fixture := newUsageFixture(t, stores)
	meterAll(t.Context(), t, stores.Usage, 100)
	all := billingBalancesOf(t, stores, fixture.org.ID, billingWindow(100, false))
	require.GreaterOrEqual(t, len(all), 2, "the fixture meters two days")
	var seen []model.BillingBalance
	cursor := billingWindow(1, false)
	for range 100 {
		page, err := stores.Billing.ListBillingBalances(t.Context(), cursor)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		last := page[len(page)-1]
		cursor.AfterOrg, cursor.AfterDay = last.OrgID, last.Day
		for _, balance := range page {
			if balance.OrgID == fixture.org.ID {
				seen = append(seen, balance)
			}
		}
	}
	assert.Equal(t, all, seen)
}

func billingCustomers(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	_, err := stores.Billing.GetBillingCustomer(t.Context(), org.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	require.NoError(t, stores.Billing.SetBillingCustomer(t.Context(), org.ID, "cus_1", "memory", at(1)))
	require.NoError(t, stores.Billing.SetBillingCustomer(t.Context(), org.ID, "cus_2", "memory", at(2)))
	got, err := stores.Billing.GetBillingCustomer(t.Context(), org.ID)
	require.NoError(t, err)
	assert.Equal(t, "cus_2", got)
	require.ErrorIs(t, stores.Billing.SetBillingCustomer(t.Context(), org.ID, "", "memory", at(1)), model.ErrInvalid)
	require.ErrorIs(t, stores.Billing.SetBillingCustomer(t.Context(), org.ID, "cus", "memory", time.Time{}), model.ErrInvalid)
}

func billingSetPlan(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	got, err := stores.Organizations.SetOrganizationPlan(t.Context(), org.ID, "starter")
	require.NoError(t, err)
	assert.Equal(t, "starter", got.Plan)
	read, err := stores.Organizations.GetOrganization(t.Context(), org.ID)
	require.NoError(t, err)
	assert.Equal(t, "starter", read.Plan)
	_, err = stores.Organizations.SetOrganizationPlan(t.Context(), org.ID, "")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = stores.Organizations.SetOrganizationPlan(t.Context(), missingOrg(t), "starter")
	require.ErrorIs(t, err, model.ErrNotFound)
}
