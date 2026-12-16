package billingaccount_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/core/billingaccount"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func creditEvent(id, kind string, org model.Organization, payment string, amount int64, currency string) memoryEvent {
	return memoryEvent{ID: id, Type: kind, Customer: customerOf(org), PaymentID: payment, Amount: amount, Currency: currency}
}

func (fix *fixture) creditBalance(t *testing.T, org model.Organization) int64 {
	t.Helper()
	balance, err := fix.store.Stores().Credits.CreditBalance(t.Context(), org.ID)
	require.NoError(t, err)
	return balance.Amount
}

func TestWebhook_aSucceededCreditPurchaseAddsCreditsOnce(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)

	result, err := fix.send(t, creditEvent("evt_1", billing.EventCreditPurchased, fix.orgA, "pi_1", 5000, "usd"))
	require.NoError(t, err)
	assert.Equal(t, billingaccount.OutcomeApplied, result.Outcome)
	assert.Equal(t, int64(5000), fix.creditBalance(t, fix.orgA))
	assert.Zero(t, fix.creditBalance(t, fix.orgB), "another organization is untouched")

	result, err = fix.send(t, creditEvent("evt_1", billing.EventCreditPurchased, fix.orgA, "pi_1", 5000, "usd"))
	require.NoError(t, err)
	assert.Equal(t, billingaccount.OutcomeDuplicate, result.Outcome, "a replayed event")
	result, err = fix.send(t, creditEvent("evt_2", billing.EventCreditPurchased, fix.orgA, "pi_1", 5000, "usd"))
	require.NoError(t, err)
	assert.Equal(t, billingaccount.OutcomeUnchanged, result.Outcome, "the same payment under another event")
	assert.Equal(t, int64(5000), fix.creditBalance(t, fix.orgA))
}

func TestWebhook_aPendingPaymentAddsNoCredits(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	result, err := fix.send(t, creditEvent("evt_p", billing.EventPaymentPending, fix.orgA, "pi_p", 5000, "usd"))
	require.NoError(t, err)
	assert.Equal(t, billingaccount.OutcomePending, result.Outcome)
	assert.Zero(t, fix.creditBalance(t, fix.orgA))
}

func TestWebhook_aRefundOrDisputeReversesThePurchase(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.send(t, creditEvent("evt_1", billing.EventCreditPurchased, fix.orgA, "pi_1", 800, "usd"))
	require.NoError(t, err)

	result, err := fix.send(t, creditEvent("evt_r", billing.EventCreditPurchaseReversed, fix.orgA, "pi_1", 0, ""))
	require.NoError(t, err)
	assert.Equal(t, billingaccount.OutcomeApplied, result.Outcome)
	assert.Zero(t, fix.creditBalance(t, fix.orgA))

	result, err = fix.send(t, creditEvent("evt_d", billing.EventCreditPurchaseReversed, fix.orgA, "pi_1", 0, ""))
	require.NoError(t, err)
	assert.Equal(t, billingaccount.OutcomeUnchanged, result.Outcome, "the dispute after the refund reverses nothing more")

	result, err = fix.send(t, creditEvent("evt_u", billing.EventCreditPurchaseReversed, fix.orgA, "pi_other", 0, ""))
	require.NoError(t, err)
	assert.Equal(t, billingaccount.OutcomeIgnored, result.Outcome, "a payment that bought nothing here")
}

func TestWebhook_aPaymentInAnotherCurrencyIsCountedNotCredited(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.send(t, creditEvent("evt_1", billing.EventCreditPurchased, fix.orgA, "pi_1", 100, "usd"))
	require.NoError(t, err)
	result, err := fix.send(t, creditEvent("evt_2", billing.EventCreditPurchased, fix.orgA, "pi_2", 100, "eur"))
	require.NoError(t, err)
	assert.Equal(t, billingaccount.OutcomeCreditRejected, result.Outcome)
	assert.Equal(t, int64(100), fix.creditBalance(t, fix.orgA))
}

func TestCreateCreditCheckout_sellsWithinTheBoundsAndTheOrganizationsMethods(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)

	url, err := fix.svc.CreateCreditCheckout(t.Context(), billingWriter(fix.orgA), 5000)
	require.NoError(t, err)
	assert.Equal(t, "https://checkout.memory.invalid/"+customerOf(fix.orgA)+"/credits", url)
	requests := fix.provider.CreditCheckouts()
	require.Len(t, requests, 1)
	assert.Equal(t, billing.CreditCheckoutRequest{
		CustomerRef: customerOf(fix.orgA), Amount: 5000, Currency: "usd", PaymentMethods: requests[0].PaymentMethods,
		SuccessURL: returnURL + "?credits=success", CancelURL: returnURL + "?credits=cancel",
	}, requests[0])
	assert.NotEmpty(t, requests[0].PaymentMethods)
	assert.NotContains(t, requests[0].PaymentMethods, model.PaymentMethodInvoice)
	assert.Contains(t, fix.actions(t, fix.orgA), billingaccount.ActionCreditCheckout)
	assert.Zero(t, fix.creditBalance(t, fix.orgA), "opening the page adds nothing")

	for _, amount := range []int64{settings.DefaultCreditPurchaseMin - 1, settings.DefaultCreditPurchaseMax + 1, 0, -1} {
		_, err := fix.svc.CreateCreditCheckout(t.Context(), billingWriter(fix.orgA), amount)
		require.ErrorIs(t, err, model.ErrInvalid, "amount %d", amount)
	}
	_, err = fix.svc.CreateCreditCheckout(t.Context(), billingWriter(fix.orgA), settings.DefaultCreditPurchaseMin)
	require.NoError(t, err, "the bounds themselves are allowed")
	_, err = fix.svc.CreateCreditCheckout(t.Context(), billingWriter(fix.orgA), settings.DefaultCreditPurchaseMax)
	require.NoError(t, err)
}

func TestCreateCreditCheckout_refusals(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.svc.CreateCreditCheckout(t.Context(), principalOf(fix.orgA, model.ScopeCreditsRead), 5000)
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = fix.svc.CreateCreditCheckout(t.Context(), model.Principal{Scopes: []model.Scope{model.ScopeBillingWrite}}, 5000)
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	_, err = fix.settings.SetOverride(t.Context(), staffAda, settings.OverrideInput{
		OrgID: fix.orgA.ID, Key: settings.KeyPaymentMethods, Value: []string{"invoice"}, Reason: "negotiated terms", Ticket: "SUP-1",
	})
	require.NoError(t, err)
	_, err = fix.svc.CreateCreditCheckout(t.Context(), billingWriter(fix.orgA), 5000)
	rejectedWith(t, err, reason.BillingByInvoice)

	_, err = fix.settings.SetOverride(t.Context(), staffAda, settings.OverrideInput{
		OrgID: fix.orgA.ID, Key: settings.KeyPaymentMethods, Value: []string{"card", "sepa_debit"}, Reason: "negotiated terms", Ticket: "SUP-1",
	})
	require.NoError(t, err)
	fix.provider.FailWith(billing.ErrTemporary)
	_, err = fix.svc.CreateCreditCheckout(t.Context(), billingWriter(fix.orgA), 5000)
	require.ErrorIs(t, err, model.ErrUnavailable)

	noReturn := ""
	disabled := newFixture(t, func(o *options) { o.returnURL = &noReturn })
	_, err = disabled.svc.CreateCreditCheckout(t.Context(), billingWriter(disabled.orgA), 5000)
	rejectedWith(t, err, reason.BillingNotEnabled)
}
