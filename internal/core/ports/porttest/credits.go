package porttest

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func newGift(t *testing.T, amount int64, n int) model.CreditEntry {
	t.Helper()
	return model.CreditEntry{
		ID: model.NewCreditEntryID(newUUID(t)), Kind: model.CreditGift, Amount: amount,
		ActorType: model.CreditActorStaff, Actor: "staff-1", Reason: "Goodwill after an outage", Ticket: "SUP-1",
		IdempotencyKey: unique("gift-"), CreatedAt: at(n),
	}
}

func newPurchase(t *testing.T, amount int64, n int) model.CreditEntry {
	t.Helper()
	return model.CreditEntry{
		ID: model.NewCreditEntryID(newUUID(t)), Kind: model.CreditPurchase, Amount: amount,
		ActorType: model.CreditActorStripe, Actor: "stripe", IdempotencyKey: unique("purchase-"), CreatedAt: at(n),
	}
}

func newReversalOf(t *testing.T, original model.CreditEntryID, n int) model.CreditEntry {
	t.Helper()
	return model.CreditEntry{
		ID: model.NewCreditEntryID(newUUID(t)), Kind: model.CreditReversal, Reverses: original,
		ActorType: model.CreditActorStaff, Actor: "staff-2", Reason: "Granted twice by mistake", Ticket: "SUP-2",
		IdempotencyKey: unique("reversal-"), CreatedAt: at(n),
	}
}

func mustAppend(t *testing.T, stores ports.Stores, org model.OrgID, entry model.CreditEntry) model.CreditEntry {
	t.Helper()
	stored, appended, err := stores.Credits.AppendCreditEntry(t.Context(), org, entry)
	require.NoError(t, err)
	require.True(t, appended)
	return stored
}

func mustBalance(t *testing.T, stores ports.Stores, org model.OrgID) int64 {
	t.Helper()
	balance, err := stores.Credits.CreditBalance(t.Context(), org)
	require.NoError(t, err)
	return balance.Amount
}

// ledgerOf returns every entry of the organization, oldest first.
func ledgerOf(t *testing.T, stores ports.Stores, org model.OrgID) []model.CreditEntry {
	t.Helper()
	var newestFirst []model.CreditEntry
	cursor := ""
	for {
		page, err := stores.Credits.ListCreditEntries(t.Context(), org, model.PageRequest{Size: 3, Cursor: cursor})
		require.NoError(t, err)
		newestFirst = append(newestFirst, page.Items...)
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	oldestFirst := make([]model.CreditEntry, len(newestFirst))
	for i := range newestFirst {
		oldestFirst[len(newestFirst)-1-i] = newestFirst[i]
	}
	return oldestFirst
}

// requireLedgerConsistent checks the invariant the scheduled check enforces:
// balance_after is the running sum of the amounts, and the balance is the sum.
func requireLedgerConsistent(t *testing.T, stores ports.Stores, org model.OrgID) {
	t.Helper()
	var running int64
	rows := ledgerOf(t, stores, org)
	for i := range rows {
		running += rows[i].Amount
		assert.Equal(t, running, rows[i].BalanceAfter, "entry %d: balance_after is the running sum", i)
		if i > 0 {
			assert.Greater(t, rows[i].Seq, rows[i-1].Seq, "entries are ordered by insertion")
		}
	}
	assert.Equal(t, running, mustBalance(t, stores, org), "the balance is the sum of the ledger")
}

// RunCreditStoreSuite runs the contract of ports.CreditStore.
func RunCreditStoreSuite(t *testing.T, newDriver TxFactory) {
	t.Helper()
	for name, run := range map[string]func(*testing.T, TxFactory){
		"the balance is derived from the ledger":                creditBalanceDerived,
		"a repeated key inserts one row":                        creditIdempotent,
		"an invalid entry is refused":                           creditInvalid,
		"the currency of an organization stays one":             creditCurrency,
		"usage cannot take more than the balance":               creditUsageBound,
		"a reversal restores the balance and keeps the entry":   creditReversal,
		"an entry is reversed once and only a gift or purchase": creditNotReversible,
		"a repeated reversal request returns the first":         creditReversalIdempotent,
		"a gift expires once, for what is left":                 creditExpiry,
		"the soonest expiry is reported":                        creditNextExpiry,
		"expiry reads a ledger longer than one page":            creditExpiryLongLedger,
		"expired gifts are listed across organizations":         creditListExpired,
		"the ledger is listed newest first and paged":           creditList,
		"another tenant sees nothing":                           creditIsolation,
		"concurrent appends keep balance_after consistent":      creditConcurrent,
		"the consistency check":                                 creditCheck,
		"entries work inside a transaction":                     creditInTransaction,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			run(t, newDriver)
		})
	}
}

func creditBalanceDerived(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	empty, err := stores.Credits.CreditBalance(t.Context(), org.ID)
	require.NoError(t, err)
	assert.Equal(t, model.CreditBalance{Currency: model.DefaultCreditCurrency}, empty)

	gift := mustAppend(t, stores, org.ID, newGift(t, 500, 1))
	byKey, err := stores.Credits.GetCreditEntryByKey(t.Context(), org.ID, gift.IdempotencyKey)
	require.NoError(t, err)
	assert.Equal(t, gift.ID, byKey.ID)
	_, err = stores.Credits.GetCreditEntryByKey(t.Context(), org.ID, "no-such-key")
	require.ErrorIs(t, err, model.ErrNotFound)
	assert.Equal(t, int64(500), gift.BalanceAfter)
	assert.Equal(t, model.DefaultCreditCurrency, gift.Currency)
	assert.Equal(t, org.ID, gift.OrgID)
	assert.Equal(t, int64(1), gift.Seq)
	purchase := mustAppend(t, stores, org.ID, newPurchase(t, 1250, 2))
	assert.Equal(t, int64(1750), purchase.BalanceAfter)
	usage := newPurchase(t, 1, 3)
	usage.Kind, usage.Amount, usage.ActorType, usage.Actor = model.CreditUsage, -300, model.CreditActorSystem, "system"
	assert.Equal(t, int64(1450), mustAppend(t, stores, org.ID, usage).BalanceAfter)

	balance, err := stores.Credits.CreditBalance(t.Context(), org.ID)
	require.NoError(t, err)
	assert.Equal(t, model.CreditBalance{Amount: 1450, Currency: "usd", Entries: 3}, balance)
	requireLedgerConsistent(t, stores, org.ID)

	got, err := stores.Credits.GetCreditEntry(t.Context(), org.ID, gift.ID)
	require.NoError(t, err)
	assert.Equal(t, gift.ID, got.ID)
	assert.Equal(t, "Goodwill after an outage", got.Reason)
	assert.Equal(t, "SUP-1", got.Ticket)
	_, err = stores.Credits.GetCreditEntry(t.Context(), org.ID, model.NewCreditEntryID(newUUID(t)))
	require.ErrorIs(t, err, model.ErrNotFound)
}

func creditIdempotent(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	gift := newGift(t, 500, 1)
	first := mustAppend(t, stores, org.ID, gift)

	retry := gift
	retry.ID = model.NewCreditEntryID(newUUID(t))
	again, appended, err := stores.Credits.AppendCreditEntry(t.Context(), org.ID, retry)
	require.NoError(t, err)
	assert.False(t, appended, "the second request inserts nothing")
	assert.Equal(t, first.ID, again.ID, "and returns the first entry")
	assert.Equal(t, int64(500), mustBalance(t, stores, org.ID))
	assert.Len(t, ledgerOf(t, stores, org.ID), 1)

	different := retry
	different.Amount = 900
	_, _, err = stores.Credits.AppendCreditEntry(t.Context(), org.ID, different)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict, "the same key with another amount is not a retry")

	otherOrg := newOrg(t, stores)
	other := retry
	other.ID = model.NewCreditEntryID(newUUID(t))
	_, appended, err = stores.Credits.AppendCreditEntry(t.Context(), otherOrg.ID, other)
	require.NoError(t, err)
	assert.True(t, appended, "keys are unique per organization")
}

func creditInvalid(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	for name, mutate := range map[string]func(*model.CreditEntry){
		"zero gift":            func(e *model.CreditEntry) { e.Amount = 0 },
		"negative gift":        func(e *model.CreditEntry) { e.Amount = -5 },
		"huge gift":            func(e *model.CreditEntry) { e.Amount = model.MaxCreditAmount + 1 },
		"no key":               func(e *model.CreditEntry) { e.IdempotencyKey = "" },
		"gift without reason":  func(e *model.CreditEntry) { e.Reason = "" },
		"gift without ticket":  func(e *model.CreditEntry) { e.Ticket = "" },
		"reason with an email": func(e *model.CreditEntry) { e.Reason = "Refund for jane@example.org" },
		"reason too long":      func(e *model.CreditEntry) { e.Reason = repeat("a", model.MaxCreditReasonRunes+1) },
		"bad currency":         func(e *model.CreditEntry) { e.Currency = "US$" },
		"unknown kind":         func(e *model.CreditEntry) { e.Kind = "bonus" },
		"unknown actor type":   func(e *model.CreditEntry) { e.ActorType = "robot" },
		"no created_at":        func(e *model.CreditEntry) { e.CreatedAt = time.Time{} },
		"expiry through append": func(e *model.CreditEntry) {
			e.Kind, e.Amount, e.ActorType, e.Actor = model.CreditExpiry, -1, model.CreditActorSystem, "system"
		},
		"reversal through append": func(e *model.CreditEntry) {
			e.Kind, e.Reverses = model.CreditReversal, model.NewCreditEntryID(newUUID(t))
		},
		"purchase that expires": func(e *model.CreditEntry) { e.Kind, e.ExpiresAt = model.CreditPurchase, at(99) },
	} {
		bad := newGift(t, 100, 1)
		mutate(&bad)
		_, _, err := stores.Credits.AppendCreditEntry(t.Context(), org.ID, bad)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
	assert.Zero(t, mustBalance(t, stores, org.ID))
}

func repeat(s string, n int) string {
	out := make([]byte, 0, len(s)*n)
	for range n {
		out = append(out, s...)
	}
	return string(out)
}

func creditCurrency(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	first := newGift(t, 100, 1)
	first.Currency = "eur"
	assert.Equal(t, "eur", mustAppend(t, stores, org.ID, first).Currency)

	second := newGift(t, 100, 2)
	assert.Equal(t, "eur", mustAppend(t, stores, org.ID, second).Currency, "an entry without a currency takes the ledger's")
	third := newGift(t, 100, 3)
	third.Currency = "usd"
	_, _, err := stores.Credits.AppendCreditEntry(t.Context(), org.ID, third)
	require.ErrorIs(t, err, model.ErrInvalid)
	balance, err := stores.Credits.CreditBalance(t.Context(), org.ID)
	require.NoError(t, err)
	assert.Equal(t, "eur", balance.Currency)
}

func creditUsageBound(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	mustAppend(t, stores, org.ID, newGift(t, 100, 1))
	usage := func(amount int64) model.CreditEntry {
		entry := newPurchase(t, 1, 2)
		entry.Kind, entry.Amount, entry.ActorType, entry.Actor = model.CreditUsage, amount, model.CreditActorSystem, "system"
		return entry
	}
	_, _, err := stores.Credits.AppendCreditEntry(t.Context(), org.ID, usage(-101))
	require.ErrorIs(t, err, model.ErrInvalid)
	assert.Equal(t, int64(0), mustAppend(t, stores, org.ID, usage(-100)).BalanceAfter)
}

func creditReversal(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	mustAppend(t, stores, org.ID, newPurchase(t, 1000, 1))
	gift := mustAppend(t, stores, org.ID, newGift(t, 500, 2))
	assert.Equal(t, int64(1500), mustBalance(t, stores, org.ID))

	reversal, appended, err := stores.Credits.ReverseCreditEntry(t.Context(), org.ID, newReversalOf(t, gift.ID, 3))
	require.NoError(t, err)
	assert.True(t, appended)
	assert.Equal(t, model.CreditReversal, reversal.Kind)
	assert.Equal(t, gift.ID, reversal.Reverses)
	assert.Equal(t, int64(-500), reversal.Amount)
	assert.Equal(t, int64(1000), reversal.BalanceAfter)
	assert.Equal(t, int64(1000), mustBalance(t, stores, org.ID), "the balance is back where it was")

	original, err := stores.Credits.GetCreditEntry(t.Context(), org.ID, gift.ID)
	require.NoError(t, err)
	assert.Equal(t, gift.Amount, original.Amount, "the original is untouched")
	assert.Equal(t, gift.BalanceAfter, original.BalanceAfter)
	assert.Equal(t, gift.Reason, original.Reason)
	assert.Equal(t, gift.Seq, original.Seq)
	requireLedgerConsistent(t, stores, org.ID)
}

func creditNotReversible(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	gift := mustAppend(t, stores, org.ID, newGift(t, 500, 1))
	reversal, _, err := stores.Credits.ReverseCreditEntry(t.Context(), org.ID, newReversalOf(t, gift.ID, 2))
	require.NoError(t, err)

	requireNotReversible := func(name string, original model.CreditEntryID) {
		t.Helper()
		_, _, err := stores.Credits.ReverseCreditEntry(t.Context(), org.ID, newReversalOf(t, original, 9))
		var rejection *model.RejectionError
		require.ErrorAs(t, err, &rejection, name)
		assert.Equal(t, reason.CreditEntryNotReversible, rejection.Reason, name)
	}
	requireNotReversible("a second reversal of the same entry", gift.ID)
	requireNotReversible("a reversal of a reversal", reversal.ID)

	usage := newPurchase(t, 1, 3)
	usage.Kind, usage.Amount, usage.ActorType, usage.Actor = model.CreditUsage, -10, model.CreditActorSystem, "system"
	requireNotReversible("a usage entry", mustAppendReturningID(t, stores, org.ID, newPurchase(t, 100, 3), usage))

	_, _, err = stores.Credits.ReverseCreditEntry(t.Context(), org.ID, newReversalOf(t, model.NewCreditEntryID(newUUID(t)), 9))
	require.ErrorIs(t, err, model.ErrNotFound, "an unknown entry")
	otherOrg := newOrg(t, stores)
	_, _, err = stores.Credits.ReverseCreditEntry(t.Context(), otherOrg.ID, newReversalOf(t, gift.ID, 9))
	require.ErrorIs(t, err, model.ErrNotFound, "an entry of another organization")
	requireLedgerConsistent(t, stores, org.ID)
}

// mustAppendReturningID appends funding, then usage, and returns the usage ID.
func mustAppendReturningID(t *testing.T, stores ports.Stores, org model.OrgID, funding, usage model.CreditEntry) model.CreditEntryID {
	t.Helper()
	mustAppend(t, stores, org, funding)
	return mustAppend(t, stores, org, usage).ID
}

func creditReversalIdempotent(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	gift := mustAppend(t, stores, org.ID, newGift(t, 500, 1))
	request := newReversalOf(t, gift.ID, 2)
	first, appended, err := stores.Credits.ReverseCreditEntry(t.Context(), org.ID, request)
	require.NoError(t, err)
	require.True(t, appended)

	retry := request
	retry.ID = model.NewCreditEntryID(newUUID(t))
	again, appended, err := stores.Credits.ReverseCreditEntry(t.Context(), org.ID, retry)
	require.NoError(t, err)
	assert.False(t, appended)
	assert.Equal(t, first.ID, again.ID)
	assert.Equal(t, int64(0), mustBalance(t, stores, org.ID))
	assert.Len(t, ledgerOf(t, stores, org.ID), 2)

	elsewhere := request
	elsewhere.Reverses = model.NewCreditEntryID(newUUID(t))
	_, _, err = stores.Credits.ReverseCreditEntry(t.Context(), org.ID, elsewhere)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict, "the key was used for another entry")
}

func creditExpiry(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	gift := newGift(t, 500, 1)
	gift.ExpiresAt = at(100)
	storedGift := mustAppend(t, stores, org.ID, gift)
	mustAppend(t, stores, org.ID, newPurchase(t, 200, 2))

	_, _, err := stores.Credits.ExpireCreditGift(t.Context(), org.ID, storedGift.ID, model.NewCreditEntryID(newUUID(t)), at(99))
	require.ErrorIs(t, err, model.ErrInvalid, "before its expiry")
	_, _, err = stores.Credits.ExpireCreditGift(t.Context(), org.ID, model.NewCreditEntryID(newUUID(t)), model.NewCreditEntryID(newUUID(t)), at(101))
	require.ErrorIs(t, err, model.ErrNotFound)

	entryID := model.NewCreditEntryID(newUUID(t))
	expiry, appended, err := stores.Credits.ExpireCreditGift(t.Context(), org.ID, storedGift.ID, entryID, at(101))
	require.NoError(t, err)
	assert.True(t, appended)
	assert.Equal(t, model.CreditExpiry, expiry.Kind)
	assert.Equal(t, int64(-500), expiry.Amount)
	assert.Equal(t, int64(200), expiry.BalanceAfter)
	assert.Equal(t, model.CreditActorSystem, expiry.ActorType)

	again, appended, err := stores.Credits.ExpireCreditGift(t.Context(), org.ID, storedGift.ID, model.NewCreditEntryID(newUUID(t)), at(102))
	require.NoError(t, err)
	assert.False(t, appended, "a gift expires once")
	assert.Equal(t, expiry.ID, again.ID)
	assert.Equal(t, int64(200), mustBalance(t, stores, org.ID))

	_, _, err = stores.Credits.ReverseCreditEntry(t.Context(), org.ID, newReversalOf(t, storedGift.ID, 103))
	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection, "an expired gift cannot be reversed")
	assert.Equal(t, reason.CreditEntryNotReversible, rejection.Reason)
	requireLedgerConsistent(t, stores, org.ID)

	t.Run("credit already used is not taken back", func(t *testing.T) {
		other := newOrg(t, stores)
		used := newGift(t, 500, 1)
		used.ExpiresAt = at(100)
		storedUsed := mustAppend(t, stores, other.ID, used)
		spend := newPurchase(t, 1, 2)
		spend.Kind, spend.Amount, spend.ActorType, spend.Actor = model.CreditUsage, -350, model.CreditActorSystem, "system"
		mustAppend(t, stores, other.ID, spend)
		taken, _, err := stores.Credits.ExpireCreditGift(t.Context(), other.ID, storedUsed.ID, model.NewCreditEntryID(newUUID(t)), at(101))
		require.NoError(t, err)
		assert.Equal(t, int64(-150), taken.Amount)
		assert.Zero(t, taken.BalanceAfter)
	})

	t.Run("a reversed gift expires for nothing", func(t *testing.T) {
		other := newOrg(t, stores)
		reversed := newGift(t, 500, 1)
		reversed.ExpiresAt = at(100)
		storedReversed := mustAppend(t, stores, other.ID, reversed)
		mustAppend(t, stores, other.ID, newPurchase(t, 300, 2))
		_, _, err := stores.Credits.ReverseCreditEntry(t.Context(), other.ID, newReversalOf(t, storedReversed.ID, 3))
		require.NoError(t, err)
		zero, _, err := stores.Credits.ExpireCreditGift(t.Context(), other.ID, storedReversed.ID, model.NewCreditEntryID(newUUID(t)), at(101))
		require.NoError(t, err)
		assert.Zero(t, zero.Amount)
		assert.Equal(t, int64(300), zero.BalanceAfter)
	})
}

func creditNextExpiry(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	none, err := stores.Credits.NextCreditExpiry(t.Context(), org.ID, at(0))
	require.NoError(t, err)
	assert.True(t, none.At.IsZero())

	late, soon := newGift(t, 300, 1), newGift(t, 200, 2)
	late.ExpiresAt, soon.ExpiresAt = at(500), at(200)
	mustAppend(t, stores, org.ID, late)
	storedSoon := mustAppend(t, stores, org.ID, soon)
	mustAppend(t, stores, org.ID, newGift(t, 50, 3)) // never expires

	next, err := stores.Credits.NextCreditExpiry(t.Context(), org.ID, at(10))
	require.NoError(t, err)
	sameTime(t, at(200), next.At)
	assert.Equal(t, int64(200), next.Amount)

	next, err = stores.Credits.NextCreditExpiry(t.Context(), org.ID, at(200))
	require.NoError(t, err)
	sameTime(t, at(500), next.At)
	assert.Equal(t, int64(300), next.Amount, "a gift whose time has come is not 'next'")

	_, _, err = stores.Credits.ReverseCreditEntry(t.Context(), org.ID, newReversalOf(t, storedSoon.ID, 4))
	require.NoError(t, err)
	next, err = stores.Credits.NextCreditExpiry(t.Context(), org.ID, at(10))
	require.NoError(t, err)
	sameTime(t, at(500), next.At)
}

// A gift's remainder depends on every entry, so a driver that reads the
// ledger in pages must not stop at the first one.
func creditExpiryLongLedger(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	for i := range model.MaxCreditPage {
		mustAppend(t, stores, org.ID, newPurchase(t, 1, i))
	}
	gift := newGift(t, 500, model.MaxCreditPage)
	gift.ExpiresAt = at(1000)
	mustAppend(t, stores, org.ID, gift)

	next, err := stores.Credits.NextCreditExpiry(t.Context(), org.ID, at(500))
	require.NoError(t, err)
	assert.EqualValues(t, 500, next.Amount)

	expiry, appended, err := stores.Credits.ExpireCreditGift(t.Context(), org.ID, gift.ID,
		model.NewCreditEntryID(newUUID(t)), at(2000))
	require.NoError(t, err)
	require.True(t, appended)
	assert.EqualValues(t, -500, expiry.Amount)
	assert.EqualValues(t, model.MaxCreditPage, mustBalance(t, stores, org.ID))
}

func creditListExpired(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, transactor := newDriver(t)
	ctx := t.Context()
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	giftsOf := map[model.OrgID][]model.CreditEntryID{}
	for _, org := range []model.OrgID{orgA.ID, orgB.ID} {
		for n := range 2 {
			gift := newGift(t, 100, n)
			gift.ExpiresAt = at(50)
			giftsOf[org] = append(giftsOf[org], mustAppend(t, stores, org, gift).ID)
		}
	}
	future := newGift(t, 100, 5)
	future.ExpiresAt = at(900)
	mustAppend(t, stores, orgA.ID, future)

	var all []model.ExpirableGift
	after := model.ExpirableGift{}
	for {
		page, err := stores.Credits.ListExpiredCreditGifts(ctx, at(60), after, 3)
		require.NoError(t, err)
		all = append(all, page...)
		if len(page) < 3 {
			break
		}
		after = page[len(page)-1]
	}
	assert.Len(t, all, 4, "the gifts of both organizations, none that is still in the future")
	for i := 1; i < len(all); i++ {
		assert.Positive(t, compareExpirable(all[i], all[i-1]), "ordered by organization and entry, no repeats")
	}

	_, _, err := stores.Credits.ExpireCreditGift(ctx, orgA.ID, giftsOf[orgA.ID][0], model.NewCreditEntryID(newUUID(t)), at(60))
	require.NoError(t, err)
	remaining, err := stores.Credits.ListExpiredCreditGifts(ctx, at(60), model.ExpirableGift{}, 10)
	require.NoError(t, err)
	assert.Len(t, remaining, 3, "an expired gift is no longer listed")

	_, err = stores.Credits.ListExpiredCreditGifts(ctx, at(60), model.ExpirableGift{}, 0)
	require.ErrorIs(t, err, model.ErrInvalid)

	require.NoError(t, transactor.InTenantTx(ctx, orgB.ID, func(ctx context.Context, tx ports.Stores) error {
		own, err := tx.Credits.ListExpiredCreditGifts(ctx, at(60), model.ExpirableGift{}, 10)
		require.NoError(t, err)
		require.Len(t, own, 2)
		for _, gift := range own {
			assert.Equal(t, orgB.ID, gift.OrgID, "inside a tenant transaction only that tenant's gifts are visible")
		}
		return nil
	}))
}

func compareExpirable(a, b model.ExpirableGift) int {
	if a.OrgID != b.OrgID {
		if a.OrgID > b.OrgID {
			return 1
		}
		return -1
	}
	switch {
	case a.EntryID > b.EntryID:
		return 1
	case a.EntryID < b.EntryID:
		return -1
	}
	return 0
}

func creditList(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	ids := make([]model.CreditEntryID, 0, 7)
	for n := range 7 {
		ids = append(ids, mustAppend(t, stores, org.ID, newGift(t, int64(10+n), n)).ID)
	}
	first, err := stores.Credits.ListCreditEntries(t.Context(), org.ID, model.PageRequest{Size: 3})
	require.NoError(t, err)
	require.Len(t, first.Items, 3)
	assert.Equal(t, ids[6], first.Items[0].ID, "newest first")
	require.NotEmpty(t, first.NextCursor)

	all := ledgerOf(t, stores, org.ID)
	require.Len(t, all, 7, "every entry once across the pages")
	for i := range all {
		assert.Equal(t, ids[i], all[i].ID)
	}
	last, err := stores.Credits.ListCreditEntries(t.Context(), org.ID, model.PageRequest{Size: 100})
	require.NoError(t, err)
	assert.Len(t, last.Items, 7)
	assert.Empty(t, last.NextCursor)

	_, err = stores.Credits.ListCreditEntries(t.Context(), org.ID, model.PageRequest{Cursor: "!"})
	require.ErrorIs(t, err, model.ErrInvalid)
	empty, err := stores.Credits.ListCreditEntries(t.Context(), newOrg(t, stores).ID, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, empty.Items)
	assert.NotNil(t, empty.Items)
}

func creditIsolation(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, transactor := newDriver(t)
	ctx := t.Context()
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	gift := mustAppend(t, stores, orgA.ID, newGift(t, 500, 1))

	_, err := stores.Credits.GetCreditEntry(ctx, orgB.ID, gift.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	assert.Zero(t, mustBalance(t, stores, orgB.ID))
	assert.Empty(t, ledgerOf(t, stores, orgB.ID))
	none, err := stores.Credits.NextCreditExpiry(ctx, orgB.ID, at(0))
	require.NoError(t, err)
	assert.True(t, none.At.IsZero())

	require.NoError(t, transactor.InTenantTx(ctx, orgB.ID, func(ctx context.Context, tx ports.Stores) error {
		_, _, err := tx.Credits.AppendCreditEntry(ctx, orgA.ID, newGift(t, 1, 2))
		require.ErrorIs(t, err, model.ErrNotFound, "a transaction of one tenant cannot write another's ledger")
		_, err = tx.Credits.GetCreditEntry(ctx, orgA.ID, gift.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		return nil
	}))
	assert.Equal(t, int64(500), mustBalance(t, stores, orgA.ID))
}

func creditConcurrent(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	const writers = 20
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	gifts := make([]model.CreditEntry, writers)
	for n := range gifts {
		gifts[n] = newGift(t, 1, n)
	}
	for n := range gifts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := stores.Credits.AppendCreditEntry(t.Context(), org.ID, gifts[n])
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	rows := ledgerOf(t, stores, org.ID)
	require.Len(t, rows, writers)
	seen := map[int64]bool{}
	for i := range rows {
		seen[rows[i].BalanceAfter] = true
	}
	assert.Len(t, seen, writers, "every append saw the balance of the one before it: no two share a balance_after")
	assert.Equal(t, int64(writers), mustBalance(t, stores, org.ID))
	requireLedgerConsistent(t, stores, org.ID)
}

func creditCheck(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, transactor := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, stores)
	empty, err := stores.Credits.CheckCreditLedgers(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, model.CreditCheck{}, empty)

	mustAppend(t, stores, org.ID, newPurchase(t, 100, 1))
	gift := mustAppend(t, stores, org.ID, newGift(t, 500, 2))
	check, err := stores.Credits.CheckCreditLedgers(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), check.Ledgers)
	assert.Empty(t, check.Mismatched, "the ledger adds up")
	assert.Equal(t, int64(1), check.MissingAudit, "the staff gift has no audit row")

	// The audit row of a staff gift is found by the entry's UUID.
	require.NoError(t, transactor.InTenantTx(ctx, org.ID, func(ctx context.Context, tx ports.Stores) error {
		return tx.Audit.AppendAudit(ctx, org.ID, model.AuditEvent{
			ID: model.NewAuditEventID(newUUID(t)), OrgID: org.ID, ActorType: model.ActorStaff, ActorID: "staff-1",
			Action: model.CreditAuditGrant, ResultReason: "OK", RequestID: model.CreditAuditRequestID(gift.ID), OccurredAt: at(2),
		})
	}))
	check, err = stores.Credits.CheckCreditLedgers(ctx, 10)
	require.NoError(t, err)
	assert.Zero(t, check.MissingAudit)

	_, err = stores.Credits.CheckCreditLedgers(ctx, 0)
	require.ErrorIs(t, err, model.ErrInvalid)
}

func creditInTransaction(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, transactor := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, stores)
	require.NoError(t, transactor.InTenantTx(ctx, org.ID, func(ctx context.Context, tx ports.Stores) error {
		_, _, err := tx.Credits.AppendCreditEntry(ctx, org.ID, newGift(t, 300, 1))
		if err != nil {
			return fmt.Errorf("append: %w", err)
		}
		return nil
	}))
	assert.Equal(t, int64(300), mustBalance(t, stores, org.ID))

	errRollback := assert.AnError
	err := transactor.InTenantTx(ctx, org.ID, func(ctx context.Context, tx ports.Stores) error {
		if _, _, err := tx.Credits.AppendCreditEntry(ctx, org.ID, newGift(t, 700, 2)); err != nil {
			return fmt.Errorf("append: %w", err)
		}
		return errRollback
	})
	require.ErrorIs(t, err, errRollback)
	assert.Equal(t, int64(300), mustBalance(t, stores, org.ID), "a failed transaction leaves no entry behind")
	requireLedgerConsistent(t, stores, org.ID)
}
