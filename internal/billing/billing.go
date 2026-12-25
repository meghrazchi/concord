// Package billing is the port to a billing provider (ADR-027). The Mail Core
// owns usage and plans; a provider only receives the usage the core exports
// and, where it has webhooks, tells the core about payment events. Concord
// never stores card data and holds only an opaque customer reference per
// organization.
//
// The package imports nothing from internal/core: it is an adapter boundary
// with its own small types, so a provider can be replaced (or the whole
// feature turned off for a self-hosted deployment) without touching the
// domain. Drivers live in subpackages: memory (tests and development) and
// file (an append-only JSON Lines export that any invoicing job can read),
// and stripe (ADR-027 addendum 2026-12-16). Adding a provider means
// implementing Provider and passing billingtest.Run; a provider with hosted
// payment pages and webhooks also implements HostedPages and passes
// billingtest.RunWebhooks.
package billing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"time"
)

// Metric names a billable counter.
type Metric string

// MetricRecipientsAccepted is the recipients accepted at intake, the unit of
// the daily quota (usage_daily.accepted).
const MetricRecipientsAccepted Metric = "recipients_accepted"

// Errors a driver returns.
var (
	// ErrUnsupported means the driver does not do the operation (a file
	// export has no webhooks).
	ErrUnsupported = errors.New("billing: operation not supported by this driver")
	// ErrInvalidSignature means a webhook signature did not verify.
	ErrInvalidSignature = errors.New("billing: invalid webhook signature")
	// ErrTemporary marks a provider failure worth retrying.
	ErrTemporary = errors.New("billing: provider temporarily unavailable")
	// ErrNotConfigured means the provider lacks a configuration the
	// operation needs (a plan without a payment method configuration: run
	// `concordctl admin billing sync`).
	ErrNotConfigured = errors.New("billing: provider is not configured for this plan")
)

// Customer is what a provider learns about an organization: an opaque ID, a
// display name and the billing contact, nothing else (docs/COMPLIANCE.md
// section 7).
type Customer struct {
	// OrgID is the organization's opaque ID.
	OrgID string
	// DisplayName is the organization's name, for the invoice.
	DisplayName string
	// BillingContact is the email address invoices and payment notices go
	// to (the organization's owner). It is personal data: drivers send it to
	// the provider and nowhere else, and nothing logs it. Empty sends none.
	BillingContact string
	// ExistingRef is the reference an earlier sync returned, when the caller
	// holds one: the driver updates that customer instead of looking it up.
	ExistingRef string
}

// UsageRecord is a quantity of one metric on one UTC day. It is a delta: a
// correction of an earlier day arrives as a new record with a higher
// Revision, never as a changed one.
type UsageRecord struct {
	// IdempotencyKey identifies the record. A provider must report a key at
	// most once, so a retry or a restart never bills twice.
	IdempotencyKey string
	// CustomerRef is the provider's reference from SyncCustomer.
	CustomerRef string
	// Day is the UTC day the usage belongs to.
	Day time.Time
	// Metric is what was counted.
	Metric Metric
	// Quantity is the amount to add; positive.
	Quantity int64
	// Revision is 1 for the first report of the day and metric, then one
	// more for each correction.
	Revision int
}

// Event is a provider notification the core acts on.
type Event struct {
	// ID is the provider's event ID, for deduplication.
	ID string
	// Type is one of the Event* constants.
	Type string
	// CustomerRef is the customer the event is about; empty when the event
	// names none.
	CustomerRef string
	// Plan is the name of the plan the customer is on now, for
	// EventPlanChanged: the provider's price mapped back to a plan. Empty
	// means the price is not one of Concord's plans.
	Plan string
	// DueAt is the date an invoice with net terms is due, for
	// EventPaymentFailed. The failure counts from then, never before; zero
	// means it counts from the time the core receives the event.
	DueAt time.Time
	// PaymentID is the provider's payment (a Stripe payment intent), for
	// EventCreditPurchased and EventCreditPurchaseReversed: the key that
	// makes the ledger entry idempotent.
	PaymentID string
	// Amount is the amount paid in the smallest unit of Currency, for
	// EventCreditPurchased. One credit is one such unit.
	Amount int64
	// Currency is the lower-case ISO 4217 code of Amount.
	Currency string
}

// Event types.
const (
	// EventPaymentFailed means the customer stopped paying.
	EventPaymentFailed = "payment_failed"
	// EventPaymentRecovered means the customer paid again.
	EventPaymentRecovered = "payment_recovered"
	// EventPaymentPending means a payment that confirms later (a bank debit
	// or transfer) is on its way. It never pauses sending.
	EventPaymentPending = "payment_pending"
	// EventPlanChanged means the customer changed plan at the provider.
	EventPlanChanged = "plan_changed"
	// EventPlanEnded means the subscription ended: the customer is on the
	// default plan again.
	EventPlanEnded = "plan_ended"
	// EventCreditPurchased means a credit purchase was paid: only a payment
	// that succeeded, never one that is still pending. It carries PaymentID,
	// Amount and Currency.
	EventCreditPurchased = "credit_purchased"
	// EventCreditPurchaseReversed means a credit purchase was refunded in
	// full or disputed. It carries PaymentID.
	EventCreditPurchaseReversed = "credit_purchase_reversed"
	// EventIgnored is a verified event the core has nothing to do for.
	EventIgnored = "ignored"
)

// Provider is a billing provider (ADR-027 point 4).
type Provider interface {
	// Name is the driver name ("memory", "file", ...).
	Name() string
	// SyncCustomer creates or updates the provider's customer for an
	// organization and returns its reference. Calling it again with the
	// same OrgID returns the same reference.
	SyncCustomer(ctx context.Context, customer Customer) (ref string, err error)
	// ReportUsage reports one record. It is idempotent on IdempotencyKey: a
	// second call with a key already reported succeeds and changes nothing.
	ReportUsage(ctx context.Context, record UsageRecord) error
	// HandleWebhook verifies and parses a provider webhook request. It
	// returns ErrInvalidSignature for a request that does not verify and
	// ErrUnsupported when the driver has no webhooks.
	HandleWebhook(ctx context.Context, header http.Header, body []byte) (Event, error)
}

// CheckoutRequest asks for a hosted page where the customer subscribes to a
// plan or changes it.
type CheckoutRequest struct {
	// CustomerRef is the provider's reference from SyncCustomer.
	CustomerRef string
	// Plan is the plan being bought.
	Plan string
	// PriceKey is the lookup key of the price of Plan for the chosen
	// interval; the provider resolves it to its current price.
	PriceKey string
	// UsagePriceKey is the lookup key of the metered price added to the
	// subscription; empty when the plan has none.
	UsagePriceKey string
	// PaymentMethods are the methods this customer may pay with, set only
	// when the organization's methods differ from its plan's (a staff
	// override); empty uses the provider configuration of Plan.
	PaymentMethods []string
	// SuccessURL and CancelURL are where the provider sends the customer
	// back. They come from configuration, never from the request.
	SuccessURL, CancelURL string
}

// PaymentMethodConfig is the payment methods one plan offers, from the
// catalog.
type PaymentMethodConfig struct {
	// Plan is the plan name.
	Plan string
	// Methods are the catalog values (card, sepa_debit, ...).
	Methods []string
}

// Drift is one difference between the catalog and the provider's payment
// method configuration of a plan.
type Drift struct {
	// Plan is the plan whose configuration differs.
	Plan string
	// Kind is "missing" (no configuration yet) or "changed".
	Kind string
	// Detail names what differs, for example "paypal: want on, have off".
	Detail string
}

// Drift kinds.
const (
	DriftMissing = "missing"
	DriftChanged = "changed"
)

// HostedPages is implemented by a provider that hosts the payment pages and
// keeps the customer's saved methods (ADR-027 point 5): Concord only
// receives the URL.
type HostedPages interface {
	// CreateCheckoutURL returns the URL of a hosted checkout for the request.
	CreateCheckoutURL(ctx context.Context, request CheckoutRequest) (string, error)
	// CreatePortalURL returns the URL of the hosted page where the customer
	// manages saved payment methods, invoices and the plan, and goes back to
	// returnURL.
	CreatePortalURL(ctx context.Context, customerRef, returnURL string) (string, error)
	// SyncPaymentMethods makes the provider's configuration match configs,
	// one per plan, and returns the differences it found. With dryRun it
	// changes nothing.
	SyncPaymentMethods(ctx context.Context, configs []PaymentMethodConfig, dryRun bool) ([]Drift, error)
}

// PriceSpec is one price the catalog wants at the provider: a plan's
// recurring price for an interval, or its metered usage price at zero.
type PriceSpec struct {
	// Plan is the plan name; its product is ProductID.
	Plan string
	// ProductID is the provider product that holds the plan's prices.
	ProductID string
	// ProductName is the product's display name.
	ProductName string
	// LookupKey is how the provider finds the price.
	LookupKey string
	// Interval is "monthly" or "yearly".
	Interval string
	// Metered marks the usage price: reported usage, billed at AmountCents
	// (zero).
	Metered bool
	// AmountCents is the unit amount in the smallest unit of Currency.
	AmountCents int64
	// Currency is the lower-case ISO 4217 code.
	Currency string
}

// PricePages is implemented by a provider that holds prices found by lookup
// key.
type PricePages interface {
	// SyncPrices makes the provider's products and prices match specs and
	// returns what differed: "missing" for a price created, "changed" for one
	// whose amount differs (a new price takes the lookup key and the old one
	// is archived, so existing subscriptions keep what they pay). It is
	// idempotent; with dryRun it changes nothing.
	SyncPrices(ctx context.Context, specs []PriceSpec, dryRun bool) ([]Drift, error)
}

// CreditPurposeKey and CreditPurposeValue are the metadata a credit purchase
// carries on its payment, so the webhook tells it from a subscription
// payment.
const (
	CreditPurposeKey   = "concord_purpose"
	CreditPurposeValue = "credit_purchase"
)

// CreditCheckoutRequest asks for a hosted page where the customer pays for
// credits once.
type CreditCheckoutRequest struct {
	// CustomerRef is the provider's reference from SyncCustomer.
	CustomerRef string
	// Amount is the price in the smallest unit of Currency; one credit is
	// one such unit. It is already within the catalog bounds.
	Amount int64
	// Currency is the lower-case ISO 4217 code.
	Currency string
	// PaymentMethods are the methods the organization may pay with (its
	// effective billing.payment_methods).
	PaymentMethods []string
	// SuccessURL and CancelURL come from configuration, never the request.
	SuccessURL, CancelURL string
}

// CreditPages is implemented by a provider that sells credits on a hosted
// page. The credits are added only when the payment succeeds
// (EventCreditPurchased), never when the page is opened.
type CreditPages interface {
	// CreateCreditCheckoutURL returns the URL of a one-time payment page.
	CreateCreditCheckoutURL(ctx context.Context, request CreditCheckoutRequest) (string, error)
}

// SignHMAC returns the hex HMAC-SHA256 of body under secret, the scheme
// providers use to sign webhooks.
func SignHMAC(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyHMAC checks signature (hex) against body in constant time.
func VerifyHMAC(secret, body []byte, signature string) error {
	want, err := hex.DecodeString(signature)
	if err != nil {
		return ErrInvalidSignature
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	if !hmac.Equal(mac.Sum(nil), want) {
		return ErrInvalidSignature
	}
	return nil
}

// Validate checks a record before a driver reports it.
func (r UsageRecord) Validate() error {
	switch {
	case r.IdempotencyKey == "":
		return errors.New("billing: usage record needs an idempotency key")
	case r.CustomerRef == "":
		return errors.New("billing: usage record needs a customer reference")
	case r.Metric == "":
		return errors.New("billing: usage record needs a metric")
	case r.Quantity <= 0:
		return errors.New("billing: usage record quantity must be positive")
	case r.Revision < 1:
		return errors.New("billing: usage record revision must be at least 1")
	case r.Day.IsZero():
		return errors.New("billing: usage record needs a day")
	}
	return nil
}

// Kinds of a change of a customer's credit balance at the provider.
const (
	// BalanceAdjustment is a change Concord made (it mirrors a ledger
	// entry) or one made by hand at the provider.
	BalanceAdjustment = "adjustment"
	// BalanceApplied is credit the provider used to pay an invoice before
	// charging the payment method.
	BalanceApplied = "applied"
	// BalanceUnapplied is credit the provider gave back (a voided invoice).
	BalanceUnapplied = "unapplied"
	// BalanceOther is any other change the provider made.
	BalanceOther = "other"
)

// BalanceChange is one change of a customer's credit balance.
type BalanceChange struct {
	// ID is the provider's ID of the change.
	ID string
	// Kind is one of the Balance* constants.
	Kind string
	// Amount is signed, in the smallest unit of Currency: positive adds
	// credit, negative uses or removes it.
	Amount int64
	// Currency is the lower-case ISO 4217 code.
	Currency string
	// InvoiceID is the invoice of a BalanceApplied or BalanceUnapplied
	// change.
	InvoiceID string
	// EntryID is the Concord ledger entry an adjustment mirrors; empty for
	// a change Concord did not make.
	EntryID string
}

// BalanceState is a customer's credit at the provider.
type BalanceState struct {
	// Credit is what the provider will take off the next invoices, in the
	// smallest unit of the currency. Negative means the customer owes.
	Credit int64
	// Changes are every change, oldest first.
	Changes []BalanceChange
}

// CreditAdjustment mirrors one ledger entry to the provider.
type CreditAdjustment struct {
	// CustomerRef is the provider's reference from SyncCustomer.
	CustomerRef string
	// EntryID is the ledger entry; a provider applies one entry once.
	EntryID string
	// Amount is signed: positive adds credit, negative removes it.
	Amount int64
	// Currency is the lower-case ISO 4217 code.
	Currency string
}

// Validate checks an adjustment before a driver sends it.
func (a CreditAdjustment) Validate() error {
	switch {
	case a.CustomerRef == "":
		return errors.New("billing: a credit adjustment needs a customer reference")
	case a.EntryID == "":
		return errors.New("billing: a credit adjustment needs a ledger entry")
	case a.Amount == 0:
		return errors.New("billing: a credit adjustment must not be zero")
	case a.Currency == "":
		return errors.New("billing: a credit adjustment needs a currency")
	}
	return nil
}

// CreditBalances is implemented by a provider that keeps a customer balance
// it takes off invoices before charging (ADR-027 addendum, credits). The
// Concord ledger stays the source of truth: the core mirrors its entries
// with AdjustCredit and reads back what invoices used with CreditState.
type CreditBalances interface {
	// CreditState returns the customer's credit and every change of it.
	CreditState(ctx context.Context, customerRef string) (BalanceState, error)
	// AdjustCredit changes the customer's credit by the adjustment. It is
	// idempotent on EntryID.
	AdjustCredit(ctx context.Context, adjustment CreditAdjustment) error
}
