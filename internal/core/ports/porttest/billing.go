package porttest

import (
	"context"
	"fmt"
	"slices"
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
		"a metered day is open until it is exported":           billingOpenUntilExported,
		"a revision and a key are recorded once":               billingRecordedOnce,
		"an invalid export is refused":                         billingInvalidExport,
		"the filter is validated":                              billingFilterValidated,
		"balances are paged":                                   billingPaged,
		"customers":                                            billingCustomers,
		"set the organization plan":                            billingSetPlan,
		"a customer reference finds only its own organization": billingFindCustomerOrg,
		"payment state is stored, listed and removed":          billingPaymentState,
		"payment state of another tenant is invisible":         billingPaymentStateIsolation,
		"webhook event IDs are remembered once":                billingEvents,
		"organizations without a customer are listed":          billingUnprovisioned,
		"customers with a credit ledger are listed":            billingCreditCustomers,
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

func billingFindCustomerOrg(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	first, second := newOrg(t, stores), newOrg(t, stores)
	ref := unique("cus_")
	require.NoError(t, stores.Billing.SetBillingCustomer(t.Context(), first.ID, ref, "stripe", at(1)))
	require.NoError(t, stores.Billing.SetBillingCustomer(t.Context(), second.ID, unique("cus_"), "stripe", at(1)))

	found, err := stores.Billing.FindBillingCustomerOrg(t.Context(), "stripe", ref)
	require.NoError(t, err)
	assert.Equal(t, first.ID, found)

	_, err = stores.Billing.FindBillingCustomerOrg(t.Context(), "memory", ref)
	require.ErrorIs(t, err, model.ErrNotFound, "the same reference at another provider is another customer")
	_, err = stores.Billing.FindBillingCustomerOrg(t.Context(), "stripe", ref+"x")
	require.ErrorIs(t, err, model.ErrNotFound, "only an exact reference matches")
	_, err = stores.Billing.FindBillingCustomerOrg(t.Context(), "stripe", "")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = stores.Billing.FindBillingCustomerOrg(t.Context(), "", ref)
	require.ErrorIs(t, err, model.ErrInvalid)
}

func billingPaymentState(t *testing.T, newDriver TxFactory) {
	t.Helper()
	ctx := t.Context()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	_, err := stores.Billing.GetBillingPaymentState(ctx, org.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "an organization whose payments are fine has no state")

	grace := model.BillingPaymentState{Status: model.PaymentStateGrace, FailedAt: at(2), PreviousPlan: "growth"}
	require.NoError(t, stores.Billing.PutBillingPaymentState(ctx, org.ID, grace))
	got, err := stores.Billing.GetBillingPaymentState(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, model.BillingPaymentState{OrgID: org.ID, Status: "grace", FailedAt: at(2), PreviousPlan: "growth"}, got)

	listed, err := stores.Billing.ListBillingPaymentStates(ctx, model.PaymentStateGrace, "", 10)
	require.NoError(t, err)
	assert.Contains(t, listed, got)
	restrictedList, err := stores.Billing.ListBillingPaymentStates(ctx, model.PaymentStateRestricted, "", 10)
	require.NoError(t, err)
	for _, state := range restrictedList {
		assert.NotEqual(t, org.ID, state.OrgID)
	}

	restricted := model.BillingPaymentState{Status: model.PaymentStateRestricted, FailedAt: at(2), PreviousPlan: "growth", RestrictedAt: at(9)}
	require.NoError(t, stores.Billing.PutBillingPaymentState(ctx, org.ID, restricted), "a state is replaced")
	got, err = stores.Billing.GetBillingPaymentState(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, model.PaymentStateRestricted, got.Status)
	assert.Equal(t, at(9), got.RestrictedAt)

	for name, invalid := range map[string]model.BillingPaymentState{
		"an unknown status":                {Status: "paused", FailedAt: at(1)},
		"no failure time":                  {Status: model.PaymentStateGrace},
		"restricted without its own time":  {Status: model.PaymentStateRestricted, FailedAt: at(1)},
		"a previous plan that is too long": {Status: model.PaymentStateGrace, FailedAt: at(1), PreviousPlan: string(make([]byte, 40))},
	} {
		require.ErrorIs(t, stores.Billing.PutBillingPaymentState(ctx, org.ID, invalid), model.ErrInvalid, name)
	}
	require.ErrorIs(t, stores.Billing.PutBillingPaymentState(ctx, missingOrg(t), grace), model.ErrNotFound)

	require.NoError(t, stores.Billing.DeleteBillingPaymentState(ctx, org.ID))
	require.NoError(t, stores.Billing.DeleteBillingPaymentState(ctx, org.ID), "removing none succeeds")
	_, err = stores.Billing.GetBillingPaymentState(ctx, org.ID)
	require.ErrorIs(t, err, model.ErrNotFound)

	_, err = stores.Billing.ListBillingPaymentStates(ctx, "paused", "", 10)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = stores.Billing.ListBillingPaymentStates(ctx, model.PaymentStateGrace, "", 0)
	require.ErrorIs(t, err, model.ErrInvalid)
}

func billingPaymentStateIsolation(t *testing.T, newDriver TxFactory) {
	t.Helper()
	ctx := t.Context()
	stores, tx := newDriver(t)
	first, second := newOrg(t, stores), newOrg(t, stores)
	state := model.BillingPaymentState{Status: model.PaymentStateGrace, FailedAt: at(2), PreviousPlan: "growth"}
	require.NoError(t, stores.Billing.PutBillingPaymentState(ctx, first.ID, state))
	require.NoError(t, stores.Billing.SetBillingCustomer(ctx, first.ID, "cus_isolated", "stripe", at(1)))

	require.NoError(t, tx.InTenantTx(ctx, second.ID, func(ctx context.Context, inTx ports.Stores) error {
		_, err := inTx.Billing.FindBillingCustomerOrg(ctx, "stripe", "cus_isolated")
		require.ErrorIs(t, err, model.ErrNotFound, "another tenant's customer must look absent")
		_, err = inTx.Billing.GetBillingPaymentState(ctx, first.ID)
		require.ErrorIs(t, err, model.ErrNotFound, "another tenant's state must look absent")
		require.ErrorIs(t, inTx.Billing.PutBillingPaymentState(ctx, first.ID, state), model.ErrNotFound)
		require.ErrorIs(t, inTx.Billing.DeleteBillingPaymentState(ctx, first.ID), model.ErrNotFound)
		listed, err := inTx.Billing.ListBillingPaymentStates(ctx, model.PaymentStateGrace, "", 10)
		require.NoError(t, err)
		assert.Empty(t, listed, "a tenant's list holds only its own states")
		return nil
	}))
	_, err := stores.Billing.GetBillingPaymentState(ctx, first.ID)
	require.NoError(t, err, "the state of the first organization is untouched")
}

func billingEvents(t *testing.T, newDriver TxFactory) {
	t.Helper()
	ctx := t.Context()
	stores, _ := newDriver(t)
	id := unique("evt_")

	seen, err := stores.Billing.HasBillingEvent(ctx, "stripe", id)
	require.NoError(t, err)
	assert.False(t, seen)
	isNew, err := stores.Billing.RecordBillingEvent(ctx, "stripe", id, at(1))
	require.NoError(t, err)
	assert.True(t, isNew)
	isNew, err = stores.Billing.RecordBillingEvent(ctx, "stripe", id, at(2))
	require.NoError(t, err)
	assert.False(t, isNew, "a replayed event is not new")
	seen, err = stores.Billing.HasBillingEvent(ctx, "stripe", id)
	require.NoError(t, err)
	assert.True(t, seen)
	other, err := stores.Billing.HasBillingEvent(ctx, "memory", id)
	require.NoError(t, err)
	assert.False(t, other, "event IDs are per provider")

	_, err = stores.Billing.RecordBillingEvent(ctx, "", id, at(1))
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = stores.Billing.RecordBillingEvent(ctx, "stripe", "", at(1))
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = stores.Billing.RecordBillingEvent(ctx, "stripe", id, time.Time{})
	require.ErrorIs(t, err, model.ErrInvalid)

	removed, err := stores.Billing.PruneBillingEvents(ctx, at(1))
	require.NoError(t, err)
	assert.Zero(t, removed, "the cutoff is exclusive")
	removed, err = stores.Billing.PruneBillingEvents(ctx, at(2))
	require.NoError(t, err)
	assert.Equal(t, int64(1), removed)
	seen, err = stores.Billing.HasBillingEvent(ctx, "stripe", id)
	require.NoError(t, err)
	assert.False(t, seen, "a pruned event is forgotten")
}

// billingListed pages through the unprovisioned organizations one at a time
// and returns the given ones it saw.
func billingListed(t *testing.T, stores ports.Stores, provider string, wanted ...model.OrgID) []model.OrgID {
	t.Helper()
	var found []model.OrgID
	after := model.OrgID("")
	for {
		page, err := stores.Billing.ListUnprovisionedBillingOrganizations(t.Context(), provider, after, model.MaxBillingBalancePage)
		require.NoError(t, err)
		for _, id := range page {
			if slices.Contains(wanted, id) {
				found = append(found, id)
			}
		}
		if len(page) < model.MaxBillingBalancePage {
			return found
		}
		after = page[len(page)-1]
	}
}

func billingUnprovisioned(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	provider := unique("provider-")
	synced, other := newOrg(t, stores), newOrg(t, stores)
	require.NoError(t, stores.Billing.SetBillingCustomer(t.Context(), synced.ID, unique("cus_"), provider, at(1)))

	assert.Equal(t, []model.OrgID{other.ID}, billingListed(t, stores, provider, synced.ID, other.ID))
	assert.Len(t, billingListed(t, stores, unique("provider-"), synced.ID, other.ID), 2, "a customer at another provider does not count")

	for name, call := range map[string]func() error{
		"no provider": func() error {
			_, err := stores.Billing.ListUnprovisionedBillingOrganizations(t.Context(), "", "", 1)
			return fmt.Errorf("list: %w", err)
		},
		"no limit": func() error {
			_, err := stores.Billing.ListCreditBillingCustomers(t.Context(), provider, "", 0)
			return fmt.Errorf("list: %w", err)
		},
	} {
		assert.ErrorIs(t, call(), model.ErrInvalid, name)
	}
}

func billingCreditCustomers(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	provider := unique("provider-")
	withLedger, without := newOrg(t, stores), newOrg(t, stores)
	ref := unique("cus_")
	require.NoError(t, stores.Billing.SetBillingCustomer(t.Context(), withLedger.ID, ref, provider, at(1)))
	require.NoError(t, stores.Billing.SetBillingCustomer(t.Context(), without.ID, unique("cus_"), provider, at(1)))
	_, _, err := stores.Credits.AppendCreditEntry(t.Context(), withLedger.ID, newPurchase(t, 100, 1))
	require.NoError(t, err)

	page, err := stores.Billing.ListCreditBillingCustomers(t.Context(), provider, "", model.MaxBillingBalancePage)
	require.NoError(t, err)
	assert.Equal(t, []model.BillingCustomer{{OrgID: withLedger.ID, Ref: ref}}, page)
	page, err = stores.Billing.ListCreditBillingCustomers(t.Context(), provider, withLedger.ID, 1)
	require.NoError(t, err)
	assert.Empty(t, page)
}
