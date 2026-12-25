package credits_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/credits"
	"github.com/meghrazchi/concord/internal/core/model"
)

func TestUsageIsCappedAtTheBalanceAndReturnedOnce(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	invoice := credits.UsageInput{OrgID: fix.orgA.ID, Provider: "memory", InvoiceID: "in_1", Amount: 900}

	outcome, err := fix.svc.RecordUsage(t.Context(), invoice)
	require.NoError(t, err)
	assert.Equal(t, credits.OutcomeNothingToUse, outcome, "an empty ledger")

	_, err = fix.svc.RecordPurchase(t.Context(), purchase(fix.orgA, "pi_1", 500))
	require.NoError(t, err)
	for _, want := range []string{credits.OutcomeRecorded, credits.OutcomeDuplicate} {
		outcome, err = fix.svc.RecordUsage(t.Context(), invoice)
		require.NoError(t, err)
		assert.Equal(t, want, outcome)
	}
	balance, entries, err := fix.svc.LedgerState(t.Context(), fix.orgA.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 0, balance.Amount, "never below zero")
	require.Len(t, entries, 2)
	assert.Equal(t, model.CreditUsage, entries[1].Kind, "oldest first")
	assert.EqualValues(t, -500, entries[1].Amount)

	for _, want := range []string{credits.OutcomeRecorded, credits.OutcomeDuplicate} {
		outcome, err = fix.svc.ReturnUsage(t.Context(), fix.orgA.ID, "memory", "in_1")
		require.NoError(t, err)
		assert.Equal(t, want, outcome)
	}
	balance, _, err = fix.svc.LedgerState(t.Context(), fix.orgA.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 500, balance.Amount)

	outcome, err = fix.svc.ReturnUsage(t.Context(), fix.orgA.ID, "memory", "in_unknown")
	require.NoError(t, err)
	assert.Equal(t, credits.OutcomeUnknownPurchase, outcome)
	_, err = fix.svc.RecordUsage(t.Context(), credits.UsageInput{OrgID: fix.orgA.ID})
	require.ErrorIs(t, err, model.ErrInvalid)
}
