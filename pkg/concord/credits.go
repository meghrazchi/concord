package concord

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// Credit entry kinds. The set may grow: treat a kind you do not know as
// informational.
const (
	CreditKindGift     = "gift"
	CreditKindPurchase = "purchase"
	CreditKindUsage    = "usage"
	CreditKindExpiry   = "expiry"
	CreditKindReversal = "reversal"
)

// Credits is an organization's credit balance. Amounts are integers in the
// smallest unit of the currency (cents for USD or EUR).
type Credits struct {
	// Balance is derived from the append-only ledger.
	Balance int64 `json:"balance"`
	// Currency is the lower-case ISO 4217 code, for example "usd".
	Currency string `json:"currency"`
	// NextExpiryAt is when the soonest expiring gift expires; nil when none
	// does.
	NextExpiryAt *time.Time `json:"next_expiry_at"`
	// NextExpiryAmount is how much of the balance expires then.
	NextExpiryAmount int64 `json:"next_expiry_amount"`
}

// CreditEntry is one row of the credit ledger. A row is never changed: a
// correction is a new reversal that names the row it cancels.
type CreditEntry struct {
	ID string `json:"id"`
	// Kind is one of the CreditKind* values.
	Kind string `json:"kind"`
	// Amount is signed; negative takes credit.
	Amount int64 `json:"amount"`
	// BalanceAfter is the balance after this entry.
	BalanceAfter int64  `json:"balance_after"`
	Currency     string `json:"currency"`
	// ActorType is "staff", "system" or "stripe".
	ActorType string `json:"actor_type"`
	// Reason says why a gift or reversal was made; it holds no personal data.
	Reason string `json:"reason"`
	// Reverses is the entry a reversal cancels.
	Reverses *string `json:"reverses"`
	// ExpiresAt is when a gift's unused amount expires.
	ExpiresAt *time.Time `json:"expires_at"`
	CreatedAt *time.Time `json:"created_at"`
}

// GetCredits returns the organization's credit balance (GET /v1/credits). It
// needs credits:read. An organization reads credits and never writes them.
func (c *Client) GetCredits(ctx context.Context) (*Credits, error) {
	var out Credits
	if err := c.do(ctx, http.MethodGet, "/v1/credits", nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListCreditLedger returns one page of the credit ledger, newest first (GET
// /v1/credits/ledger). It needs credits:read.
func (c *Client) ListCreditLedger(ctx context.Context, o *ListOptions) (*Page[CreditEntry], error) {
	return getPage[CreditEntry](ctx, c, "/v1/credits/ledger", o.values())
}

// CreditCheckoutRequest names the amount of credits to buy.
type CreditCheckoutRequest struct {
	// Amount is in the smallest unit of the ledger currency; one credit
	// costs one unit. It must be within the platform's purchase bounds.
	Amount int64 `json:"amount"`
}

// CreateCreditCheckout returns the billing provider's hosted payment page
// for buying credits (POST /v1/billing/credits/checkout). The credits are
// added when the provider confirms the payment, never when the page opens.
// It needs billing:write. Errors: ErrBillingNotEnabled, ErrBillingByInvoice,
// ErrUnavailable when the provider fails, and an invalid-argument error for
// an amount outside the bounds.
func (c *Client) CreateCreditCheckout(ctx context.Context, req *CreditCheckoutRequest) (*BillingSession, error) {
	if req == nil || req.Amount <= 0 {
		return nil, errors.New("concord: a credit checkout needs a positive amount")
	}
	var out BillingSession
	if err := c.do(ctx, http.MethodPost, "/v1/billing/credits/checkout", nil, req, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}
