package model

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUsageConsumesExpiringGiftsBeforeOtherCredit(t *testing.T) {
	t.Parallel()
	soon := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	later := soon.AddDate(0, 1, 0)
	entries := []CreditEntry{
		{ID: "never", Kind: CreditGift, Amount: 100},
		{ID: "later", Kind: CreditGift, Amount: 100, ExpiresAt: later},
		{ID: "paid", Kind: CreditPurchase, Amount: 500},
		{ID: "soon", Kind: CreditGift, Amount: 100, ExpiresAt: soon},
		{ID: "use1", Kind: CreditUsage, Amount: -130},
	}
	left := GiftRemainders(entries)
	assert.Equal(t, int64(0), left["soon"])
	assert.Equal(t, int64(70), left["later"])
	assert.Equal(t, int64(100), left["never"])
	assert.Equal(t, ExpiringCredit{At: later, Amount: 70}, NextExpiringCredit(entries, soon.Add(-time.Hour), 670))

	returned := append(slices.Clone(entries), CreditEntry{ID: "back", Kind: CreditReversal, Reverses: "use1", Amount: 130})
	left = GiftRemainders(returned)
	assert.Equal(t, int64(100), left["soon"], "given back to where it came from")
	assert.Equal(t, int64(100), left["later"])
	assert.Equal(t, ExpiringCredit{}, NextExpiringCredit(returned, later, 800), "nothing expires after that")
	assert.Equal(t, ExpiringCredit{}, NextExpiringCredit(returned, soon.Add(-time.Hour), 0), "no balance, nothing to lose")
}

func TestOnlyTheSystemReversesUsage(t *testing.T) {
	t.Parallel()
	used := CreditEntry{Kind: CreditUsage, Amount: -40}
	amount, err := ReverseAmount(used, nil, nil, CreditActorSystem)
	require.NoError(t, err)
	assert.Equal(t, int64(40), amount)
	_, err = ReverseAmount(used, nil, nil, CreditActorStaff)
	assert.Error(t, err)
}
