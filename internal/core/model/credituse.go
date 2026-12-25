package model

import (
	"slices"
	"strings"
	"time"
)

// creditShare is the part of one gift a usage entry consumed.
type creditShare struct {
	gift   CreditEntryID
	amount int64
}

// GiftRemainders returns what is left of every gift of a ledger, given all
// its entries oldest first. Usage consumes gift credit before purchased
// credit, the gift that expires soonest first, so an expiry never takes back
// credit that was already used and never takes purchased credit that was not.
// A reversal of a gift and its expiry empty it; a reversal of a usage entry
// (credit the provider gave back) returns what that entry consumed.
func GiftRemainders(entries []CreditEntry) map[CreditEntryID]int64 {
	remaining := map[CreditEntryID]int64{}
	var gifts []CreditEntry
	consumed := map[CreditEntryID][]creditShare{}
	for i := range entries {
		entry := &entries[i]
		switch entry.Kind {
		case CreditGift:
			remaining[entry.ID] = entry.Amount
			gifts = append(gifts, *entry)
			slices.SortStableFunc(gifts, bySoonestExpiry)
		case CreditUsage:
			consumed[entry.ID] = consume(gifts, remaining, -entry.Amount)
		case CreditReversal:
			if _, isGift := remaining[entry.Reverses]; isGift {
				remaining[entry.Reverses] = max(0, remaining[entry.Reverses]+entry.Amount)
			}
			for _, share := range consumed[entry.Reverses] {
				remaining[share.gift] += share.amount
			}
		case CreditExpiry:
			for j := range gifts {
				if CreditExpiryKey(gifts[j].ID) == entry.IdempotencyKey {
					remaining[gifts[j].ID] = 0
				}
			}
		case CreditPurchase:
			// Purchased credit does not expire; it is what usage takes after
			// the gifts.
		}
	}
	return remaining
}

// bySoonestExpiry orders gifts that expire before gifts that never do.
func bySoonestExpiry(a, b CreditEntry) int {
	switch {
	case a.ExpiresAt.IsZero() && b.ExpiresAt.IsZero():
		return 0
	case a.ExpiresAt.IsZero():
		return 1
	case b.ExpiresAt.IsZero():
		return -1
	}
	return a.ExpiresAt.Compare(b.ExpiresAt)
}

// consume takes amount from the gifts in order and says from which.
func consume(gifts []CreditEntry, remaining map[CreditEntryID]int64, amount int64) []creditShare {
	var shares []creditShare
	for i := range gifts {
		taken := min(amount, remaining[gifts[i].ID])
		if taken <= 0 {
			continue
		}
		remaining[gifts[i].ID] -= taken
		amount -= taken
		shares = append(shares, creditShare{gift: gifts[i].ID, amount: taken})
	}
	return shares
}

// NextExpiringCredit returns the soonest expiry after now of a gift with
// credit left, given all entries oldest first and the balance. Zero when no
// gift expires.
func NextExpiringCredit(entries []CreditEntry, now time.Time, balance int64) ExpiringCredit {
	remaining := GiftRemainders(entries)
	var gifts []CreditEntry
	for i := range entries {
		entry := &entries[i]
		if entry.Kind == CreditGift && entry.ExpiresAt.After(now) && remaining[entry.ID] > 0 {
			gifts = append(gifts, *entry)
		}
	}
	if len(gifts) == 0 || balance <= 0 {
		return ExpiringCredit{}
	}
	soonest := slices.MinFunc(gifts, func(a, b CreditEntry) int {
		if c := bySoonestExpiry(a, b); c != 0 {
			return c
		}
		return strings.Compare(string(a.ID), string(b.ID))
	})
	return ExpiringCredit{At: soonest.ExpiresAt, Amount: min(remaining[soonest.ID], balance)}
}
