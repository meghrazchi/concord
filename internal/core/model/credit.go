package model

import (
	"encoding/base64"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Credit ledger limits (ADR-027 addendum 2026-12-16, credits and gift
// credits).
const (
	// MaxCreditReasonRunes bounds the reason of a gift or a reversal.
	MaxCreditReasonRunes = 200
	// MaxCreditActorLen bounds the actor of an entry: a staff identifier,
	// "system" or "stripe".
	MaxCreditActorLen = MaxSettingActorLen
	// MaxCreditAmount bounds one entry's amount, in the smallest currency
	// unit. It is far above any sensible grant or purchase and far below the
	// int64 limit, so no sum of entries can overflow.
	MaxCreditAmount int64 = 1_000_000_000_000
	// MaxCreditPage bounds one ListCreditEntries call.
	MaxCreditPage = MaxPageSize
	// MaxCreditExpiryHorizon is how far ahead a gift may expire.
	MaxCreditExpiryHorizon = 5 * 366 * 24 * time.Hour
	// DefaultCreditCurrency is the currency of an organization's first
	// ledger entry when the caller names none: the ledger counts in the
	// smallest unit of one currency per organization.
	DefaultCreditCurrency = "usd"
)

// CreditEntryID identifies one ledger entry ("cre_...").
type CreditEntryID string

// PrefixCreditEntry is the ID prefix of a credit ledger entry.
const PrefixCreditEntry = "cre"

// NewCreditEntryID formats u as a CreditEntryID.
func NewCreditEntryID(u UUID) CreditEntryID { return CreditEntryID(formatID(PrefixCreditEntry, u)) }

// ParseCreditEntryID validates s and returns it as a CreditEntryID.
func ParseCreditEntryID(s string) (CreditEntryID, error) {
	return parseTyped[CreditEntryID](PrefixCreditEntry, "entry_id", s)
}

// UUID returns the identifier's UUID.
func (id CreditEntryID) UUID() (UUID, error) {
	return parseID(PrefixCreditEntry, "entry_id", string(id))
}

// CreditKind says what an entry is.
type CreditKind string

// Entry kinds.
const (
	// CreditGift is a staff grant.
	CreditGift CreditKind = "gift"
	// CreditPurchase is a confirmed provider payment.
	CreditPurchase CreditKind = "purchase"
	// CreditUsage is credit consumed by billed usage.
	CreditUsage CreditKind = "usage"
	// CreditExpiry removes what is left of an expired gift.
	CreditExpiry CreditKind = "expiry"
	// CreditReversal cancels an earlier gift or purchase.
	CreditReversal CreditKind = "reversal"
)

// Valid reports whether k is a kind.
func (k CreditKind) Valid() bool {
	switch k {
	case CreditGift, CreditPurchase, CreditUsage, CreditExpiry, CreditReversal:
		return true
	}
	return false
}

// Reversible reports whether an entry of this kind can be reversed.
func (k CreditKind) Reversible() bool { return k == CreditGift || k == CreditPurchase }

// CreditActorType says who wrote an entry.
type CreditActorType string

// Actor types.
const (
	// CreditActorStaff is a platform staff member (gift, reversal).
	CreditActorStaff CreditActorType = "staff"
	// CreditActorSystem is the core (usage, expiry).
	CreditActorSystem CreditActorType = "system"
	// CreditActorStripe is the billing provider (purchase, and the reversal
	// of a refunded or disputed purchase).
	CreditActorStripe CreditActorType = "stripe"
)

// Valid reports whether t is an actor type.
func (t CreditActorType) Valid() bool {
	return t == CreditActorStaff || t == CreditActorSystem || t == CreditActorStripe
}

// CreditEntry is one row of an organization's credit ledger. Rows are only
// ever inserted: a mistake is fixed by a CreditReversal that names the
// original.
type CreditEntry struct {
	// ID identifies the entry.
	ID CreditEntryID
	// OrgID is the organization.
	OrgID OrgID
	// Seq orders the organization's entries by insertion. The store sets it.
	Seq int64
	// Kind says what the entry is.
	Kind CreditKind
	// Amount is signed, in the smallest unit of Currency (cents for USD or
	// EUR); positive adds credit. No floating point anywhere.
	Amount int64
	// Currency is a lower-case ISO 4217 code, the same on every entry of an
	// organization.
	Currency string
	// BalanceAfter is the balance after this entry. The store computes it
	// under the organization's ledger lock.
	BalanceAfter int64
	// ActorType and Actor say who wrote the entry: a staff ID, "system" or
	// "stripe".
	ActorType CreditActorType
	Actor     string
	// Reason and Ticket are required for a gift and a reversal by staff.
	// The reason never holds personal data (checked by charset and length).
	Reason string
	Ticket string
	// Reverses is the entry a reversal cancels.
	Reverses CreditEntryID
	// ExpiresAt is when a gift's unused amount expires; zero for none.
	ExpiresAt time.Time
	// IdempotencyKey makes a repeated request insert nothing new. It is
	// unique per organization.
	IdempotencyKey string
	// CreatedAt is the UTC time of the insert.
	CreatedAt time.Time
}

// CreditBalance is an organization's balance derived from its ledger.
type CreditBalance struct {
	// Amount is the sum of the ledger's amounts, in the smallest unit.
	Amount int64
	// Currency is the ledger's currency; DefaultCreditCurrency when the
	// ledger is empty.
	Currency string
	// Entries is the number of ledger rows.
	Entries int64
}

// ExpiringCredit is the soonest expiry of unused gift credit.
type ExpiringCredit struct {
	// At is when it expires; zero when no gift expires.
	At time.Time
	// Amount is the unused part of the gifts expiring at At, capped by the
	// balance.
	Amount int64
}

// ExpirableGift names a gift whose expiry has passed and that has no expiry
// entry yet (the key of the periodic expiry job).
type ExpirableGift struct {
	// OrgID is the organization.
	OrgID OrgID
	// EntryID is the gift.
	EntryID CreditEntryID
}

// CreditExpiryKey is the idempotency key of the expiry entry of a gift: one
// gift expires once. It holds the gift's UUID in its canonical text form, so
// the database can find the expiry of a gift without knowing the ID format.
func CreditExpiryKey(gift CreditEntryID) string {
	u, err := gift.UUID()
	if err != nil {
		return "expiry:" + string(gift)
	}
	return "expiry:" + u.String()
}

// CreditAuditRequestID is the request ID of the audit row of a staff grant or
// reversal: the entry's UUID in canonical text form. It links the two rows,
// and the scheduled check looks for the audit row of every staff entry by it.
func CreditAuditRequestID(entry CreditEntryID) string {
	u, err := entry.UUID()
	if err != nil {
		return string(entry)
	}
	return u.String()
}

// Audit actions of a staff grant and a staff reversal.
const (
	CreditAuditGrant   = "credit.grant"
	CreditAuditReverse = "credit.reverse"
)

// CreditPurchaseKey is the idempotency key of the purchase entry of a
// provider payment: one payment credits once, however often its event is
// delivered.
func CreditPurchaseKey(provider, paymentID string) string {
	return "purchase:" + provider + ":" + paymentID
}

// CreditPurchaseReversalKey is the idempotency key of the reversal of a
// refunded or disputed purchase.
func CreditPurchaseReversalKey(provider, paymentID string) string {
	return "purchase-reversal:" + provider + ":" + paymentID
}

// ValidCreditCurrency reports whether currency is three lower-case letters.
func ValidCreditCurrency(currency string) bool {
	if len(currency) != 3 {
		return false
	}
	for i := range len(currency) {
		if currency[i] < 'a' || currency[i] > 'z' {
			return false
		}
	}
	return true
}

// ValidCreditReason reports whether text can be a ledger reason: 1 to
// MaxCreditReasonRunes characters, letters, digits, spaces and a few
// punctuation marks. The charset keeps what usually carries personal data
// (an address, a URL, markup) out; it does not try to recognize a name.
func ValidCreditReason(text string) error {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || trimmed != text || utf8.RuneCountInString(text) > MaxCreditReasonRunes {
		return Invalid("reason", fmt.Sprintf("must be 1 to %d characters without leading or trailing spaces", MaxCreditReasonRunes))
	}
	for _, r := range text {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != ' ' && !strings.ContainsRune(".,;:!?()/_#+-'", r) {
			return Invalid("reason", "may hold letters, digits, spaces and . , ; : ! ? ( ) / _ # + - ' only; never enter personal data")
		}
	}
	return nil
}

// Validate checks an entry before it is inserted: the fields the caller
// sets (not Seq, BalanceAfter or CreatedAt, which the store sets). Errors:
// ErrInvalid naming the field.
func (e CreditEntry) Validate() error {
	if err := e.validateShape(); err != nil {
		return err
	}
	if err := e.validateSign(); err != nil {
		return err
	}
	return e.validateStaffFields()
}

func (e CreditEntry) validateShape() error {
	switch {
	case e.ID == "":
		return Invalid("id", "is required")
	case !e.Kind.Valid():
		return Invalid("kind", "is not a ledger entry kind")
	case !e.ActorType.Valid():
		return Invalid("actor_type", "is not a ledger actor type")
	case e.Actor == "" || len(e.Actor) > MaxCreditActorLen || !settingActorRE.MatchString(e.Actor):
		return Invalid("actor", "must be 1 to 64 identifier characters")
	case e.Currency != "" && !ValidCreditCurrency(e.Currency):
		return Invalid("currency", "must be a lower-case ISO 4217 code")
	case e.Amount > MaxCreditAmount || e.Amount < -MaxCreditAmount:
		return Invalid("amount", "is out of range")
	case e.Reverses != "" && e.Kind != CreditReversal:
		return Invalid("reverses", "only a reversal names an entry")
	case !e.ExpiresAt.IsZero() && e.Kind != CreditGift:
		return Invalid("expires_at", "only a gift expires")
	}
	return ValidateIdempotencyKey(e.IdempotencyKey)
}

// validateSign holds the sign each kind has: gifts and purchases add,
// usage takes, an expiry never adds, and a reversal is the opposite of the
// entry it cancels.
func (e CreditEntry) validateSign() error {
	switch e.Kind {
	case CreditGift, CreditPurchase:
		if e.Amount <= 0 {
			return Invalid("amount", "must be positive")
		}
	case CreditUsage:
		if e.Amount >= 0 {
			return Invalid("amount", "must be negative")
		}
	case CreditExpiry:
		if e.Amount > 0 {
			return Invalid("amount", "must not be positive")
		}
	case CreditReversal:
		if e.Amount == 0 {
			return Invalid("amount", "must not be zero")
		}
		if e.Reverses == "" {
			return Invalid("reverses", "a reversal names the entry it cancels")
		}
	}
	return nil
}

func (e CreditEntry) validateStaffFields() error {
	if e.Kind != CreditGift && e.Kind != CreditReversal {
		if e.Reason != "" {
			return ValidCreditReason(e.Reason)
		}
		return nil
	}
	if e.ActorType == CreditActorStaff {
		if err := ValidCreditReason(e.Reason); err != nil {
			return err
		}
		if len(e.Ticket) > MaxSettingTicketLen || !settingTicketRE.MatchString(e.Ticket) {
			return Invalid("ticket", "must be a ticket reference of 1 to 64 characters")
		}
		return nil
	}
	// The reversal of a refunded or disputed purchase is written by the
	// provider event: it has no ticket, and its reason is a fixed phrase.
	if e.Reason != "" {
		return ValidCreditReason(e.Reason)
	}
	return nil
}

// ReverseAmount returns the amount of the reversal of original, written by
// an actor of type by, and refuses what cannot be reversed. A gift or a
// purchase can be reversed; a usage entry only by the system, when the
// billing provider gives the credit back (a voided invoice). expiry is the
// original gift's expiry entry, nil when it has none, and reversal the
// existing reversal of the original, nil when there is none. Errors:
// CREDIT_ENTRY_NOT_REVERSIBLE.
func ReverseAmount(original CreditEntry, expiry, reversal *CreditEntry, by CreditActorType) (int64, error) {
	switch {
	case !original.Kind.Reversible() && (original.Kind != CreditUsage || by != CreditActorSystem):
		return 0, Reject(reason.CreditEntryNotReversible, "only a gift or a purchase can be reversed")
	case reversal != nil:
		return 0, Reject(reason.CreditEntryNotReversible, "the entry was reversed already")
	case expiry != nil:
		return 0, Reject(reason.CreditEntryNotReversible, "the gift expired; its unused amount is gone already")
	}
	return -original.Amount, nil
}

// ExpiryAmount returns the amount of the expiry entry of a gift: what is
// left of it (GiftRemainders), capped by the balance. It is never positive.
func ExpiryAmount(remaining, balance int64) int64 { return -max(0, min(remaining, balance)) }

// CreditCheck is the result of the scheduled consistency check of the
// ledgers.
type CreditCheck struct {
	// Ledgers is the number of organizations with ledger rows.
	Ledgers int64
	// Mismatched are organizations whose last balance_after differs from
	// the sum of their amounts.
	Mismatched []OrgID
	// MissingAudit counts staff gifts and reversals without a matching row
	// in the organization's audit log.
	MissingAudit int64
}

// EncodeCreditCursor encodes the position of a page of the ledger: the sequence number
// of the last entry of the previous page.
func EncodeCreditCursor(seq int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte("seq:" + strconv.FormatInt(seq, 10)))
}

// DecodeCreditCursor reads a cursor of EncodeCreditCursor; the empty cursor
// is the first page (a position above every sequence number). Errors:
// ErrInvalid.
func DecodeCreditCursor(cursor string) (int64, error) {
	if cursor == "" {
		return math.MaxInt64, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	text, found := strings.CutPrefix(string(raw), "seq:")
	if err != nil || !found || len(cursor) > 64 {
		return 0, Invalid("page_token", "malformed cursor")
	}
	seq, err := strconv.ParseInt(text, 10, 64)
	if err != nil || seq < 1 {
		return 0, Invalid("page_token", "malformed cursor")
	}
	return seq, nil
}
