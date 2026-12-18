package memory

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

var _ ports.CreditStore = (*view)(nil)

// creditTables holds credit_ledger. Rows are only appended, and, like the
// table, they are not removed with the organization (financial records).
type creditTables struct {
	// entries are the ledger of each organization in insertion order; the
	// sequence number of an entry is its index plus one.
	entries map[model.OrgID][]model.CreditEntry
	// ids are the entry IDs, unique across organizations like the primary
	// key.
	ids map[model.CreditEntryID]struct{}
}

func newCreditTables() creditTables {
	return creditTables{entries: map[model.OrgID][]model.CreditEntry{}, ids: map[model.CreditEntryID]struct{}{}}
}

func (t creditTables) clone() creditTables {
	entries := make(map[model.OrgID][]model.CreditEntry, len(t.entries))
	for org, rows := range t.entries {
		entries[org] = slices.Clone(rows)
	}
	return creditTables{entries: entries, ids: maps.Clone(t.ids)}
}

// ledger is one organization's rows.
func (t creditTables) ledger(org model.OrgID) []model.CreditEntry { return t.entries[org] }

func (t creditTables) find(org model.OrgID, id model.CreditEntryID) (model.CreditEntry, bool) {
	rows := t.entries[org]
	for i := range rows {
		if rows[i].ID == id {
			return rows[i], true
		}
	}
	return model.CreditEntry{}, false
}

func (t creditTables) findByKey(org model.OrgID, key string) (model.CreditEntry, bool) {
	rows := t.entries[org]
	for i := range rows {
		if rows[i].IdempotencyKey == key {
			return rows[i], true
		}
	}
	return model.CreditEntry{}, false
}

// reversalOf returns the reversal of the entry, nil when there is none.
func (t creditTables) reversalOf(org model.OrgID, id model.CreditEntryID) *model.CreditEntry {
	rows := t.entries[org]
	for i := range rows {
		if rows[i].Kind == model.CreditReversal && rows[i].Reverses == id {
			found := rows[i]
			return &found
		}
	}
	return nil
}

func (t creditTables) balance(org model.OrgID) model.CreditBalance {
	out := model.CreditBalance{Currency: model.DefaultCreditCurrency}
	rows := t.entries[org]
	for i := range rows {
		out.Amount += rows[i].Amount
		out.Entries++
		if i == 0 {
			out.Currency = rows[i].Currency
		}
	}
	return out
}

// insert appends entry, which has passed Validate, to the ledger. The
// caller holds the write lock.
func (t creditTables) insert(org model.OrgID, entry model.CreditEntry) (model.CreditEntry, error) {
	if _, taken := t.ids[entry.ID]; taken {
		return model.CreditEntry{}, conflict("credit entry")
	}
	current := t.balance(org)
	switch {
	case entry.Currency == "":
		entry.Currency = current.Currency
	case current.Entries > 0 && entry.Currency != current.Currency:
		return model.CreditEntry{}, model.Invalid("currency", "the organization's ledger is in "+current.Currency)
	}
	if entry.Kind == model.CreditUsage && current.Amount+entry.Amount < 0 {
		return model.CreditEntry{}, model.Invalid("amount", "is more than the balance")
	}
	entry.OrgID, entry.Seq, entry.BalanceAfter = org, current.Entries+1, current.Amount+entry.Amount
	entry.CreatedAt = entry.CreatedAt.UTC()
	t.entries[org] = append(t.entries[org], entry)
	t.ids[entry.ID] = struct{}{}
	return entry, nil
}

// begin checks a call of the ledger of orgID.
func (s *view) beginCredits(ctx context.Context, orgID model.OrgID) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if orgID == "" {
		return model.Invalid("org_id", "is required")
	}
	return nil
}

// replayed returns the entry an earlier request with the same key wrote, or
// false when the key is new. A repeat that asks for something else is a
// conflict.
func (t creditTables) replayed(org model.OrgID, entry model.CreditEntry) (model.CreditEntry, bool, error) {
	first, ok := t.findByKey(org, entry.IdempotencyKey)
	if !ok {
		return model.CreditEntry{}, false, nil
	}
	if first.Kind != entry.Kind || (entry.Kind != model.CreditReversal && first.Amount != entry.Amount) || first.Reverses != entry.Reverses {
		return model.CreditEntry{}, false, model.ErrIdempotencyConflict
	}
	return first, true, nil
}

// AppendCreditEntry implements ports.CreditStore.
func (s *view) AppendCreditEntry(ctx context.Context, orgID model.OrgID, entry model.CreditEntry) (model.CreditEntry, bool, error) {
	if err := s.beginCredits(ctx, orgID); err != nil {
		return model.CreditEntry{}, false, err
	}
	if err := entry.Validate(); err != nil {
		return model.CreditEntry{}, false, err //nolint:wrapcheck // names the field
	}
	if entry.Kind != model.CreditGift && entry.Kind != model.CreditPurchase && entry.Kind != model.CreditUsage {
		return model.CreditEntry{}, false, model.Invalid("kind", "reversals and expiries have their own calls")
	}
	if err := requireTime("created_at", entry.CreatedAt); err != nil {
		return model.CreditEntry{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if first, replay, err := s.credits.replayed(orgID, entry); err != nil || replay {
		return first, false, err
	}
	stored, err := s.credits.insert(orgID, entry)
	return stored, err == nil, err
}

// ReverseCreditEntry implements ports.CreditStore.
func (s *view) ReverseCreditEntry(ctx context.Context, orgID model.OrgID, entry model.CreditEntry) (model.CreditEntry, bool, error) {
	if err := s.beginCredits(ctx, orgID); err != nil {
		return model.CreditEntry{}, false, err
	}
	if entry.Kind != model.CreditReversal || entry.Reverses == "" {
		return model.CreditEntry{}, false, model.Invalid("reverses", "a reversal names the entry it cancels")
	}
	if err := requireTime("created_at", entry.CreatedAt); err != nil {
		return model.CreditEntry{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	probe := entry
	probe.Amount = 1
	if first, replay, err := s.credits.replayed(orgID, probe); err != nil || replay {
		return first, false, err
	}
	original, ok := s.credits.find(orgID, entry.Reverses)
	if !ok {
		return model.CreditEntry{}, false, notFound("credit entry")
	}
	var expiry *model.CreditEntry
	if found, has := s.credits.findByKey(orgID, model.CreditExpiryKey(original.ID)); has {
		expiry = &found
	}
	amount, err := model.ReverseAmount(original, expiry, s.credits.reversalOf(orgID, original.ID))
	if err != nil {
		return model.CreditEntry{}, false, err //nolint:wrapcheck // a rejection is returned as is
	}
	entry.Amount = amount
	if err := entry.Validate(); err != nil {
		return model.CreditEntry{}, false, err //nolint:wrapcheck // names the field
	}
	entry.Currency = original.Currency
	stored, err := s.credits.insert(orgID, entry)
	return stored, err == nil, err
}

// ExpireCreditGift implements ports.CreditStore.
func (s *view) ExpireCreditGift(ctx context.Context, orgID model.OrgID, giftID, entryID model.CreditEntryID, now time.Time) (model.CreditEntry, bool, error) {
	if err := s.beginCredits(ctx, orgID); err != nil {
		return model.CreditEntry{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	gift, ok := s.credits.find(orgID, giftID)
	if !ok {
		return model.CreditEntry{}, false, notFound("credit entry")
	}
	if gift.Kind != model.CreditGift || gift.ExpiresAt.IsZero() || gift.ExpiresAt.After(now) {
		return model.CreditEntry{}, false, model.Invalid("gift_id", "is not a gift whose expiry has passed")
	}
	if first, done := s.credits.findByKey(orgID, model.CreditExpiryKey(giftID)); done {
		return first, false, nil
	}
	expiry := model.CreditEntry{
		ID: entryID, Kind: model.CreditExpiry, ActorType: model.CreditActorSystem, Actor: "system",
		Amount:         model.ExpiryAmount(gift, s.credits.reversalOf(orgID, giftID), s.credits.balance(orgID).Amount),
		IdempotencyKey: model.CreditExpiryKey(giftID), CreatedAt: now,
	}
	if err := expiry.Validate(); err != nil {
		return model.CreditEntry{}, false, err //nolint:wrapcheck // names the field
	}
	stored, err := s.credits.insert(orgID, expiry)
	return stored, err == nil, err
}

// GetCreditEntry implements ports.CreditStore.
func (s *view) GetCreditEntry(ctx context.Context, orgID model.OrgID, id model.CreditEntryID) (model.CreditEntry, error) {
	if err := s.beginCredits(ctx, orgID); err != nil {
		return model.CreditEntry{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.credits.find(orgID, id)
	if !ok {
		return model.CreditEntry{}, notFound("credit entry")
	}
	return entry, nil
}

// GetCreditEntryByKey implements ports.CreditStore.
func (s *view) GetCreditEntryByKey(ctx context.Context, orgID model.OrgID, key string) (model.CreditEntry, error) {
	if err := s.beginCredits(ctx, orgID); err != nil {
		return model.CreditEntry{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.credits.findByKey(orgID, key)
	if !ok {
		return model.CreditEntry{}, notFound("credit entry")
	}
	return entry, nil
}

// CreditBalance implements ports.CreditStore.
func (s *view) CreditBalance(ctx context.Context, orgID model.OrgID) (model.CreditBalance, error) {
	if err := s.beginCredits(ctx, orgID); err != nil {
		return model.CreditBalance{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.credits.balance(orgID), nil
}

// ListCreditEntries implements ports.CreditStore.
func (s *view) ListCreditEntries(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.CreditEntry], error) {
	if err := s.beginCredits(ctx, orgID); err != nil {
		return model.Page[model.CreditEntry]{}, err
	}
	before, err := model.DecodeCreditCursor(page.Cursor)
	if err != nil {
		return model.Page[model.CreditEntry]{}, err //nolint:wrapcheck // names the field
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows := s.credits.ledger(orgID)
	out := model.Page[model.CreditEntry]{Items: []model.CreditEntry{}}
	limit := page.Limit()
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Seq >= before {
			continue
		}
		if len(out.Items) == limit {
			out.NextCursor = model.EncodeCreditCursor(out.Items[limit-1].Seq)
			break
		}
		out.Items = append(out.Items, rows[i])
	}
	return out, nil
}

// NextCreditExpiry implements ports.CreditStore.
func (s *view) NextCreditExpiry(ctx context.Context, orgID model.OrgID, now time.Time) (model.ExpiringCredit, error) {
	if err := s.beginCredits(ctx, orgID); err != nil {
		return model.ExpiringCredit{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var soonest model.ExpiringCredit
	rows := s.credits.ledger(orgID)
	for i := range rows {
		entry := &rows[i]
		if entry.Kind != model.CreditGift || entry.ExpiresAt.IsZero() || !entry.ExpiresAt.After(now) {
			continue
		}
		if _, expired := s.credits.findByKey(orgID, model.CreditExpiryKey(entry.ID)); expired {
			continue
		}
		left := entry.Amount
		if reversal := s.credits.reversalOf(orgID, entry.ID); reversal != nil {
			left += reversal.Amount
		}
		if left > 0 && (soonest.At.IsZero() || entry.ExpiresAt.Before(soonest.At)) {
			soonest = model.ExpiringCredit{At: entry.ExpiresAt, Amount: left}
		}
	}
	if !soonest.At.IsZero() {
		soonest.Amount = min(soonest.Amount, s.credits.balance(orgID).Amount)
	}
	return soonest, nil
}

// ListExpiredCreditGifts implements ports.CreditStore.
func (s *view) ListExpiredCreditGifts(ctx context.Context, now time.Time, after model.ExpirableGift, limit int) ([]model.ExpirableGift, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if limit < 1 || limit > model.MaxCreditPage {
		return nil, model.Invalid("limit", fmt.Sprintf("must be between 1 and %d", model.MaxCreditPage))
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var due []model.ExpirableGift
	for org, rows := range s.credits.entries {
		if s.tenant != "" && org != s.tenant {
			continue
		}
		for i := range rows {
			entry := &rows[i]
			if entry.Kind != model.CreditGift || entry.ExpiresAt.IsZero() || entry.ExpiresAt.After(now) {
				continue
			}
			if _, expired := s.credits.findByKey(org, model.CreditExpiryKey(entry.ID)); expired {
				continue
			}
			position := model.ExpirableGift{OrgID: org, EntryID: entry.ID}
			if after.OrgID == "" || compareGifts(position, after) > 0 {
				due = append(due, position)
			}
		}
	}
	slices.SortFunc(due, compareGifts)
	return due[:min(len(due), limit)], nil
}

func compareGifts(a, b model.ExpirableGift) int {
	if c := strings.Compare(string(a.OrgID), string(b.OrgID)); c != 0 {
		return c
	}
	return strings.Compare(string(a.EntryID), string(b.EntryID))
}

// CheckCreditLedgers implements ports.CreditStore.
func (s *view) CheckCreditLedgers(ctx context.Context, limit int) (model.CreditCheck, error) {
	if err := s.live(ctx); err != nil {
		return model.CreditCheck{}, err
	}
	if limit < 1 || limit > model.MaxCreditPage {
		return model.CreditCheck{}, model.Invalid("limit", fmt.Sprintf("must be between 1 and %d", model.MaxCreditPage))
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	audited := s.staffAuditedEntries()
	var check model.CreditCheck
	for org, rows := range s.credits.entries {
		if (s.tenant != "" && org != s.tenant) || len(rows) == 0 {
			continue
		}
		check.Ledgers++
		var sum int64
		for i := range rows {
			sum += rows[i].Amount
			if staffEntryWithoutAudit(org, &rows[i], audited) {
				check.MissingAudit++
			}
		}
		if sum != rows[len(rows)-1].BalanceAfter && len(check.Mismatched) < limit {
			check.Mismatched = append(check.Mismatched, org)
		}
	}
	slices.Sort(check.Mismatched)
	return check, nil
}

// staffAuditedEntries lists the staff grants and reversals the audit log
// names, as "org/action/request id".
func (s *view) staffAuditedEntries() map[string]struct{} {
	audited := map[string]struct{}{}
	for id := range s.audit {
		event := s.audit[id]
		if event.ActorType == model.ActorStaff && (event.Action == model.CreditAuditGrant || event.Action == model.CreditAuditReverse) {
			audited[string(event.OrgID)+"/"+event.Action+"/"+event.RequestID] = struct{}{}
		}
	}
	return audited
}

// staffEntryWithoutAudit reports a gift or reversal by staff that the audit
// log does not name.
func staffEntryWithoutAudit(org model.OrgID, entry *model.CreditEntry, audited map[string]struct{}) bool {
	if entry.ActorType != model.CreditActorStaff || (entry.Kind != model.CreditGift && entry.Kind != model.CreditReversal) {
		return false
	}
	action := model.CreditAuditGrant
	if entry.Kind == model.CreditReversal {
		action = model.CreditAuditReverse
	}
	_, ok := audited[string(org)+"/"+action+"/"+model.CreditAuditRequestID(entry.ID)]
	return !ok
}
