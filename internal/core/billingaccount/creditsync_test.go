package billingaccount_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/core/credits"
	"github.com/meghrazchi/concord/internal/core/model"
)

func (fix *fixture) buy(t *testing.T, org model.Organization, amount int64) {
	t.Helper()
	outcome, err := fix.credits.RecordPurchase(t.Context(), credits.PurchaseInput{
		OrgID: org.ID, Provider: "memory", PaymentID: "pi_1", Amount: amount, Currency: "usd",
	})
	require.NoError(t, err)
	require.Equal(t, credits.OutcomeRecorded, outcome)
}

// invoice makes the provider apply (negative) or give back (positive) credit
// on an invoice.
func (fix *fixture) invoice(org model.Organization, kind string, amount int64) {
	fix.provider.AddBalanceChange(customerOf(org), billing.BalanceChange{Kind: kind, InvoiceID: "in_1", Amount: amount, Currency: "usd"})
}

func (fix *fixture) sync(t *testing.T, org model.Organization) int64 {
	t.Helper()
	synced, err := fix.svc.SyncCredits(t.Context(), model.BillingCustomer{OrgID: org.ID, Ref: customerOf(org)})
	require.NoError(t, err)
	return synced.Drift
}

func (fix *fixture) balanceAt(t *testing.T, org model.Organization) (ledger, provider int64) {
	t.Helper()
	balance, err := fix.store.Stores().Credits.CreditBalance(t.Context(), org.ID)
	require.NoError(t, err)
	state, err := fix.provider.CreditState(t.Context(), customerOf(org))
	require.NoError(t, err)
	return balance.Amount, state.Credit
}

func TestCreditsAreUsedBeforeTheCardIsCharged(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	fix.buy(t, fix.orgA, 5000)

	assert.Zero(t, fix.sync(t, fix.orgA))
	assert.Zero(t, fix.sync(t, fix.orgA), "a second sync changes nothing")
	ledger, provider := fix.balanceAt(t, fix.orgA)
	assert.Equal(t, int64(5000), ledger)
	assert.Equal(t, int64(5000), provider)

	fix.invoice(fix.orgA, billing.BalanceApplied, -2900) // the starter month
	assert.Zero(t, fix.sync(t, fix.orgA))
	assert.Zero(t, fix.sync(t, fix.orgA), "an invoice uses credit once")
	ledger, provider = fix.balanceAt(t, fix.orgA)
	assert.Equal(t, int64(2100), ledger)
	assert.Equal(t, int64(2100), provider)
	assert.Contains(t, fix.actions(t, fix.orgA), credits.ActionUsage)

	fix.invoice(fix.orgA, billing.BalanceUnapplied, 2900)
	assert.Zero(t, fix.sync(t, fix.orgA))
	assert.Zero(t, fix.sync(t, fix.orgA))
	ledger, provider = fix.balanceAt(t, fix.orgA)
	assert.Equal(t, int64(5000), ledger, "a voided invoice gives the credit back")
	assert.Equal(t, int64(5000), provider)

	_, otherProvider := fix.balanceAt(t, fix.orgB)
	assert.Zero(t, otherProvider, "another organization is untouched")
}

func TestARefundNeverChargesThroughTheBalance(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	fix.buy(t, fix.orgA, 1000)
	require.Zero(t, fix.sync(t, fix.orgA))
	fix.invoice(fix.orgA, billing.BalanceApplied, -600)
	require.Zero(t, fix.sync(t, fix.orgA))

	_, err := fix.credits.ReversePurchase(t.Context(), fix.orgA.ID, "memory", "pi_1")
	require.NoError(t, err)
	drift := fix.sync(t, fix.orgA)
	ledger, provider := fix.balanceAt(t, fix.orgA)
	assert.Equal(t, int64(-600), ledger, "the used part is owed")
	assert.Zero(t, provider, "the balance is emptied, never made a debt")
	assert.Equal(t, int64(600), drift, "the difference is reported")
}

func TestACreditThatCannotBeExplainedIsDrift(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	fix.buy(t, fix.orgA, 100)
	require.Zero(t, fix.sync(t, fix.orgA))
	fix.provider.AddBalanceChange(customerOf(fix.orgA), billing.BalanceChange{Kind: billing.BalanceAdjustment, Amount: 70, Currency: "usd"})

	result, err := fix.svc.ReconcileCredits(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, result.Checked, "only organizations with a ledger are compared")
	assert.Equal(t, 1, result.Drifted)
	assert.Equal(t, int64(70), result.Drift)
}

func TestReconciliationStopsWhenTheProviderFails(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	fix.buy(t, fix.orgA, 100)
	fix.provider.FailWith(errors.New("down"))

	result, err := fix.svc.ReconcileCredits(t.Context())
	require.Error(t, err)
	assert.Equal(t, 1, result.Failed)
}

func TestAnInvoiceWebhookRecordsUsageAtOnce(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	fix.buy(t, fix.orgA, 5000)
	require.Zero(t, fix.sync(t, fix.orgA))
	fix.invoice(fix.orgA, billing.BalanceApplied, -2900)

	_, err := fix.send(t, event("evt_1", billing.EventPaymentRecovered, fix.orgA))
	require.NoError(t, err)
	ledger, _ := fix.balanceAt(t, fix.orgA)
	assert.Equal(t, int64(2100), ledger)
}

func TestProvisioningCreatesTheCustomer(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	owner := fix.newUser(t, "owner-c@example.test")
	org := fix.newOrg(t, "fresh", "free", owner)

	require.NoError(t, fix.svc.ProvisionCustomer(t.Context(), org.ID))
	ref, err := fix.store.Stores().Billing.GetBillingCustomer(t.Context(), org.ID)
	require.NoError(t, err)
	assert.Equal(t, "owner-c@example.test", fix.provider.Contact(ref))

	require.ErrorIs(t, fix.svc.ProvisionCustomer(t.Context(), model.NewOrgID(uuid7(t))), model.ErrNotFound)
}

func TestTheProvisioningPassCatchesWhatSignupMissed(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	org := fix.newOrg(t, "missed", "free", fix.newUser(t, "owner-d@example.test"))

	fix.provider.FailWith(errors.New("down"))
	result, err := fix.svc.ProvisionMissing(t.Context())
	require.Error(t, err)
	assert.Equal(t, 1, result.Failed)

	fix.provider.FailWith(nil)
	result, err = fix.svc.ProvisionMissing(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, result.Created, "only the organization without a customer")
	_, err = fix.store.Stores().Billing.GetBillingCustomer(t.Context(), org.ID)
	require.NoError(t, err)
	leaving := fix.newOrg(t, "leaving", "free", fix.newUser(t, "owner-e@example.test"))
	_, err = fix.store.Stores().Organizations.MarkOrganizationDeleted(t.Context(), leaving.ID, epoch)
	require.NoError(t, err)
	result, err = fix.svc.ProvisionMissing(t.Context())
	require.NoError(t, err)
	assert.Zero(t, result.Created, "an organization awaiting deletion is not sent to the provider")
}
