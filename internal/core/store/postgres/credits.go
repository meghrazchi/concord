//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

var _ ports.CreditStore = (*view)(nil)

func toCreditEntry(row *storedb.CreditLedger) model.CreditEntry {
	entry := model.CreditEntry{
		ID: model.NewCreditEntryID(model.UUID(row.ID)), OrgID: toOrgID(row.OrgID), Kind: model.CreditKind(row.Kind),
		Seq: row.Seq, Amount: row.Amount, Currency: row.Currency, BalanceAfter: row.BalanceAfter,
		ActorType: model.CreditActorType(row.ActorType), Actor: row.Actor, Reason: row.Reason, Ticket: row.Ticket,
		ExpiresAt: optionalTime(row.ExpiresAt), IdempotencyKey: row.IdempotencyKey, CreatedAt: utc(row.CreatedAt),
	}
	if row.Reverses != nil {
		entry.Reverses = model.NewCreditEntryID(model.UUID(*row.Reverses))
	}
	return entry
}

func creditEntryUUID(id model.CreditEntryID) (uuid.UUID, error) { return fromModel(id.UUID()) }

// creditLockKey names the advisory lock of one organization's ledger.
func creditLockKey(org uuid.UUID) string { return "concord.credit_ledger:" + org.String() }

// replayedCreditEntry returns the entry an earlier request with the same
// key wrote; ok is false for a new key. A repeat that asks for something
// else is an idempotency conflict.
func replayedCreditEntry(ctx context.Context, queries *storedb.Queries, org uuid.UUID, entry model.CreditEntry) (first model.CreditEntry, ok bool, err error) {
	row, err := queries.GetCreditEntryByKey(ctx, storedb.GetCreditEntryByKeyParams{OrgID: org, IdempotencyKey: entry.IdempotencyKey})
	if errors.Is(err, pgx.ErrNoRows) {
		return model.CreditEntry{}, false, nil
	}
	if err != nil {
		return model.CreditEntry{}, false, err
	}
	first = toCreditEntry(&row)
	if first.Kind != entry.Kind || (entry.Kind != model.CreditReversal && first.Amount != entry.Amount) || first.Reverses != entry.Reverses {
		return model.CreditEntry{}, false, model.ErrIdempotencyConflict
	}
	return first, true, nil
}

// insertCreditEntry computes balance_after under the ledger lock the caller
// holds and inserts the entry.
func insertCreditEntry(ctx context.Context, queries *storedb.Queries, org uuid.UUID, entry model.CreditEntry) (model.CreditEntry, error) {
	totals, err := queries.GetCreditLedgerTotals(ctx, org)
	if err != nil {
		return model.CreditEntry{}, err
	}
	currency := model.DefaultCreditCurrency
	if totals.Entries > 0 {
		if currency, err = queries.GetCreditLedgerCurrency(ctx, org); err != nil {
			return model.CreditEntry{}, err
		}
	}
	switch {
	case entry.Currency == "":
		entry.Currency = currency
	case totals.Entries > 0 && entry.Currency != currency:
		return model.CreditEntry{}, model.Invalid("currency", "the organization's ledger is in "+currency)
	}
	if entry.Kind == model.CreditUsage && totals.Balance+entry.Amount < 0 {
		return model.CreditEntry{}, model.Invalid("amount", "is more than the balance")
	}
	id, err := creditEntryUUID(entry.ID)
	if err != nil {
		return model.CreditEntry{}, err
	}
	reverses, err := optionalUUID(entry.Reverses, model.CreditEntryID.UUID)
	if err != nil {
		return model.CreditEntry{}, model.Invalid("reverses", "malformed entry id")
	}
	entry.BalanceAfter = totals.Balance + entry.Amount
	entry.OrgID = toOrgID(org)
	entry.CreatedAt = utc(entry.CreatedAt)
	entry.Seq, err = queries.InsertCreditEntry(ctx, storedb.InsertCreditEntryParams{
		ID: id, OrgID: org, Kind: string(entry.Kind), Amount: entry.Amount, Currency: entry.Currency, BalanceAfter: entry.BalanceAfter,
		ActorType: string(entry.ActorType), Actor: entry.Actor, Reason: entry.Reason, Ticket: entry.Ticket,
		Reverses: reverses, ExpiresAt: nullTime(entry.ExpiresAt), IdempotencyKey: entry.IdempotencyKey, CreatedAt: entry.CreatedAt,
	})
	return entry, err
}

// AppendCreditEntry implements ports.CreditStore.
func (v *view) AppendCreditEntry(ctx context.Context, orgID model.OrgID, entry model.CreditEntry) (model.CreditEntry, bool, error) {
	org, err := orgUUID(orgID)
	if err != nil {
		return model.CreditEntry{}, false, notFound("organization")
	}
	if err := entry.Validate(); err != nil {
		return model.CreditEntry{}, false, err
	}
	if entry.Kind != model.CreditGift && entry.Kind != model.CreditPurchase && entry.Kind != model.CreditUsage {
		return model.CreditEntry{}, false, model.Invalid("kind", "reversals and expiries have their own calls")
	}
	if entry.CreatedAt.IsZero() {
		return model.CreditEntry{}, false, model.Invalid("created_at", "must be set")
	}
	var stored model.CreditEntry
	appended := false
	err = v.tenantCall(ctx, "append credit entry", orgID, true, func(q *storedb.Queries) error {
		if err := q.LockCreditLedger(ctx, creditLockKey(org)); err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		first, replay, err := replayedCreditEntry(ctx, q, org, entry)
		if err != nil || replay {
			stored = first
			return err
		}
		stored, err = insertCreditEntry(ctx, q, org, entry)
		appended = err == nil
		return err
	})
	if err != nil {
		return model.CreditEntry{}, false, err
	}
	return stored, appended, nil
}

// ReverseCreditEntry implements ports.CreditStore.
func (v *view) ReverseCreditEntry(ctx context.Context, orgID model.OrgID, entry model.CreditEntry) (model.CreditEntry, bool, error) {
	org, err := orgUUID(orgID)
	if err != nil {
		return model.CreditEntry{}, false, notFound("organization")
	}
	if entry.Kind != model.CreditReversal || entry.Reverses == "" {
		return model.CreditEntry{}, false, model.Invalid("reverses", "a reversal names the entry it cancels")
	}
	original, err := creditEntryUUID(entry.Reverses)
	if err != nil {
		return model.CreditEntry{}, false, model.Invalid("reverses", "malformed entry id")
	}
	if entry.CreatedAt.IsZero() {
		return model.CreditEntry{}, false, model.Invalid("created_at", "must be set")
	}
	var stored model.CreditEntry
	appended := false
	err = v.tenantCall(ctx, "reverse credit entry", orgID, true, func(queries *storedb.Queries) error {
		if err := queries.LockCreditLedger(ctx, creditLockKey(org)); err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		probe := entry
		probe.Amount = 1
		first, replay, err := replayedCreditEntry(ctx, queries, org, probe)
		if err != nil || replay {
			stored = first
			return err
		}
		stored, err = reverseUnderLock(ctx, queries, org, original, entry)
		appended = err == nil
		return err
	})
	if err != nil {
		return model.CreditEntry{}, false, err
	}
	return stored, appended, nil
}

// reverseUnderLock appends the reversal of the original entry, which must
// be reversible.
func reverseUnderLock(ctx context.Context, queries *storedb.Queries, org, originalID uuid.UUID, entry model.CreditEntry) (model.CreditEntry, error) {
	row, err := queries.GetCreditEntry(ctx, storedb.GetCreditEntryParams{OrgID: org, ID: originalID})
	if err != nil {
		return model.CreditEntry{}, err
	}
	original := toCreditEntry(&row)
	reversal, err := optionalCreditEntry(queries.GetCreditReversalOf(ctx, storedb.GetCreditReversalOfParams{OrgID: org, Reverses: &originalID}))
	if err != nil {
		return model.CreditEntry{}, err
	}
	expiry, err := optionalCreditEntry(queries.GetCreditEntryByKey(ctx, storedb.GetCreditEntryByKeyParams{
		OrgID: org, IdempotencyKey: model.CreditExpiryKey(original.ID),
	}))
	if err != nil {
		return model.CreditEntry{}, err
	}
	amount, err := model.ReverseAmount(original, expiry, reversal, entry.ActorType)
	if err != nil {
		return model.CreditEntry{}, err
	}
	entry.Amount, entry.Currency = amount, original.Currency
	if err := entry.Validate(); err != nil {
		return model.CreditEntry{}, err
	}
	return insertCreditEntry(ctx, queries, org, entry)
}

// optionalCreditEntry turns "no row" into a nil entry.
func optionalCreditEntry(row storedb.CreditLedger, err error) (*model.CreditEntry, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // no entry is the answer, not an error
	}
	if err != nil {
		return nil, err
	}
	entry := toCreditEntry(&row)
	return &entry, nil
}

// ExpireCreditGift implements ports.CreditStore.
func (v *view) ExpireCreditGift(ctx context.Context, orgID model.OrgID, giftID, entryID model.CreditEntryID, now time.Time) (model.CreditEntry, bool, error) {
	org, err := orgUUID(orgID)
	if err != nil {
		return model.CreditEntry{}, false, notFound("organization")
	}
	gift, err := creditEntryUUID(giftID)
	if err != nil {
		return model.CreditEntry{}, false, notFound("credit entry")
	}
	var stored model.CreditEntry
	appended := false
	err = v.tenantCall(ctx, "expire credit gift", orgID, true, func(q *storedb.Queries) error {
		if err := q.LockCreditLedger(ctx, creditLockKey(org)); err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		stored, appended, err = expireUnderLock(ctx, q, org, gift, entryID, now)
		return err
	})
	if err != nil {
		return model.CreditEntry{}, false, err
	}
	return stored, appended, nil
}

func expireUnderLock(ctx context.Context, queries *storedb.Queries, org, giftID uuid.UUID, entryID model.CreditEntryID, now time.Time) (model.CreditEntry, bool, error) {
	row, err := queries.GetCreditEntry(ctx, storedb.GetCreditEntryParams{OrgID: org, ID: giftID})
	if err != nil {
		return model.CreditEntry{}, false, err
	}
	gift := toCreditEntry(&row)
	if gift.Kind != model.CreditGift || gift.ExpiresAt.IsZero() || gift.ExpiresAt.After(now) {
		return model.CreditEntry{}, false, model.Invalid("gift_id", "is not a gift whose expiry has passed")
	}
	done, err := optionalCreditEntry(queries.GetCreditEntryByKey(ctx, storedb.GetCreditEntryByKeyParams{OrgID: org, IdempotencyKey: model.CreditExpiryKey(gift.ID)}))
	if err != nil {
		return model.CreditEntry{}, false, err
	}
	if done != nil {
		return *done, false, nil
	}
	entries, err := allCreditEntries(ctx, queries, org)
	if err != nil {
		return model.CreditEntry{}, false, err
	}
	totals, err := queries.GetCreditLedgerTotals(ctx, org)
	if err != nil {
		return model.CreditEntry{}, false, err
	}
	expiry := model.CreditEntry{
		ID: entryID, Kind: model.CreditExpiry, ActorType: model.CreditActorSystem, Actor: "system",
		Amount:         model.ExpiryAmount(model.GiftRemainders(entries)[gift.ID], totals.Balance),
		IdempotencyKey: model.CreditExpiryKey(gift.ID), CreatedAt: now,
	}
	if err := expiry.Validate(); err != nil {
		return model.CreditEntry{}, false, err
	}
	stored, err := insertCreditEntry(ctx, queries, org, expiry)
	return stored, err == nil, err
}

// GetCreditEntry implements ports.CreditStore.
func (v *view) GetCreditEntry(ctx context.Context, orgID model.OrgID, id model.CreditEntryID) (model.CreditEntry, error) {
	org, err := orgUUID(orgID)
	if err != nil {
		return model.CreditEntry{}, notFound("organization")
	}
	entry, err := creditEntryUUID(id)
	if err != nil {
		return model.CreditEntry{}, notFound("credit entry")
	}
	var row storedb.CreditLedger
	err = v.tenantCall(ctx, "get credit entry", orgID, false, func(q *storedb.Queries) error {
		var err error
		row, err = q.GetCreditEntry(ctx, storedb.GetCreditEntryParams{OrgID: org, ID: entry})
		return err
	})
	if err != nil {
		return model.CreditEntry{}, err
	}
	return toCreditEntry(&row), nil
}

// GetCreditEntryByKey implements ports.CreditStore.
func (v *view) GetCreditEntryByKey(ctx context.Context, orgID model.OrgID, key string) (model.CreditEntry, error) {
	org, err := orgUUID(orgID)
	if err != nil {
		return model.CreditEntry{}, notFound("organization")
	}
	var row storedb.CreditLedger
	err = v.tenantCall(ctx, "get credit entry by key", orgID, false, func(q *storedb.Queries) error {
		var err error
		row, err = q.GetCreditEntryByKey(ctx, storedb.GetCreditEntryByKeyParams{OrgID: org, IdempotencyKey: key})
		return err
	})
	if err != nil {
		return model.CreditEntry{}, err
	}
	return toCreditEntry(&row), nil
}

// CreditBalance implements ports.CreditStore.
func (v *view) CreditBalance(ctx context.Context, orgID model.OrgID) (model.CreditBalance, error) {
	org, err := orgUUID(orgID)
	if err != nil {
		return model.CreditBalance{}, notFound("organization")
	}
	balance := model.CreditBalance{Currency: model.DefaultCreditCurrency}
	err = v.tenantCall(ctx, "credit balance", orgID, false, func(q *storedb.Queries) error {
		totals, err := q.GetCreditLedgerTotals(ctx, org)
		if err != nil {
			return err
		}
		balance.Amount, balance.Entries = totals.Balance, totals.Entries
		if totals.Entries > 0 {
			balance.Currency, err = q.GetCreditLedgerCurrency(ctx, org)
		}
		return err
	})
	return balance, err
}

// ListCreditEntries implements ports.CreditStore.
func (v *view) ListCreditEntries(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.CreditEntry], error) {
	org, err := orgUUID(orgID)
	if err != nil {
		return model.Page[model.CreditEntry]{}, notFound("organization")
	}
	before, err := model.DecodeCreditCursor(page.Cursor)
	if err != nil {
		return model.Page[model.CreditEntry]{}, err
	}
	var rows []storedb.CreditLedger
	err = v.tenantCall(ctx, "list credit entries", orgID, false, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ListCreditEntries(ctx, storedb.ListCreditEntriesParams{OrgID: org, BeforeSeq: before, RowLimit: pageLimit(page)})
		return err
	})
	if err != nil {
		return model.Page[model.CreditEntry]{}, err
	}
	limit := page.Limit()
	out := model.Page[model.CreditEntry]{Items: make([]model.CreditEntry, 0, min(len(rows), limit))}
	for i := range min(len(rows), limit) {
		out.Items = append(out.Items, toCreditEntry(&rows[i]))
	}
	if len(rows) > limit {
		out.NextCursor = model.EncodeCreditCursor(out.Items[limit-1].Seq)
	}
	return out, nil
}

// NextCreditExpiry implements ports.CreditStore.
func (v *view) NextCreditExpiry(ctx context.Context, orgID model.OrgID, now time.Time) (model.ExpiringCredit, error) {
	org, err := orgUUID(orgID)
	if err != nil {
		return model.ExpiringCredit{}, notFound("organization")
	}
	var soonest model.ExpiringCredit
	err = v.tenantCall(ctx, "next credit expiry", orgID, false, func(q *storedb.Queries) error {
		entries, err := allCreditEntries(ctx, q, org)
		if err != nil {
			return err
		}
		totals, err := q.GetCreditLedgerTotals(ctx, org)
		if err != nil {
			return err
		}
		soonest = model.NextExpiringCredit(entries, now, totals.Balance)
		return nil
	})
	return soonest, err
}

// allCreditEntries reads the organization's whole ledger, oldest first, one
// bounded page at a time. The ledger is append-only, so the pages are stable.
func allCreditEntries(ctx context.Context, queries *storedb.Queries, org uuid.UUID) ([]model.CreditEntry, error) {
	var out []model.CreditEntry
	afterSeq := int64(0)
	for {
		rows, err := queries.ListAllCreditEntries(ctx, storedb.ListAllCreditEntriesParams{
			OrgID: org, AfterSeq: afterSeq, RowLimit: model.MaxCreditPage,
		})
		if err != nil {
			return nil, err
		}
		for i := range rows {
			out = append(out, toCreditEntry(&rows[i]))
		}
		if len(rows) < model.MaxCreditPage {
			return out, nil
		}
		afterSeq = rows[len(rows)-1].Seq
	}
}

type expirableGiftJSON struct {
	OrgID uuid.UUID `json:"org_id"`
	ID    uuid.UUID `json:"id"`
}

// ListExpiredCreditGifts implements ports.CreditStore through the SECURITY
// DEFINER concord_list_expired_credit_gifts.
func (v *view) ListExpiredCreditGifts(ctx context.Context, now time.Time, after model.ExpirableGift, limit int) ([]model.ExpirableGift, error) {
	if limit < 1 || limit > model.MaxCreditPage {
		return nil, model.Invalid("limit", fmt.Sprintf("must be between 1 and %d", model.MaxCreditPage))
	}
	afterOrg, afterID := uuid.Nil, uuid.Nil
	if after.OrgID != "" {
		var err error
		if afterOrg, err = orgUUID(after.OrgID); err != nil {
			return nil, model.Invalid("after", "is not an organization ID")
		}
		if afterID, err = creditEntryUUID(after.EntryID); err != nil {
			return nil, model.Invalid("after", "is not an entry ID")
		}
	}
	var raw []byte
	err := v.platformCall(ctx, "list expired credit gifts", false, func(q *storedb.Queries) error {
		var err error
		raw, err = q.ListExpiredCreditGifts(ctx, storedb.ListExpiredCreditGiftsParams{
			Now: now, AfterOrg: afterOrg, AfterID: afterID, RowLimit: int64(limit),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	var rows []expirableGiftJSON
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("postgres: list expired credit gifts: decode: %w", err)
	}
	out := make([]model.ExpirableGift, len(rows))
	for i := range rows {
		out[i] = model.ExpirableGift{OrgID: toOrgID(rows[i].OrgID), EntryID: model.NewCreditEntryID(model.UUID(rows[i].ID))}
	}
	return out, nil
}

type creditCheckJSON struct {
	Ledgers      int64       `json:"ledgers"`
	Mismatched   []uuid.UUID `json:"mismatched"`
	MissingAudit int64       `json:"missing_audit"`
}

// CheckCreditLedgers implements ports.CreditStore through the SECURITY
// DEFINER concord_check_credit_ledgers.
func (v *view) CheckCreditLedgers(ctx context.Context, limit int) (model.CreditCheck, error) {
	if limit < 1 || limit > model.MaxCreditPage {
		return model.CreditCheck{}, model.Invalid("limit", fmt.Sprintf("must be between 1 and %d", model.MaxCreditPage))
	}
	var raw []byte
	err := v.platformCall(ctx, "check credit ledgers", false, func(q *storedb.Queries) error {
		var err error
		raw, err = q.CheckCreditLedgers(ctx, int64(limit))
		return err
	})
	if err != nil {
		return model.CreditCheck{}, err
	}
	var decoded creditCheckJSON
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return model.CreditCheck{}, fmt.Errorf("postgres: check credit ledgers: decode: %w", err)
	}
	check := model.CreditCheck{Ledgers: decoded.Ledgers, MissingAudit: decoded.MissingAudit}
	for _, org := range decoded.Mismatched {
		check.Mismatched = append(check.Mismatched, toOrgID(org))
	}
	return check, nil
}
