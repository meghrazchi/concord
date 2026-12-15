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
// file (an append-only JSON Lines export that any invoicing job can read).
// ADR-027 does not name a provider; adding one means implementing Provider
// and passing billingtest.Run.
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
)

// Customer is what a provider learns about an organization: an opaque ID and
// a display name, nothing else (docs/COMPLIANCE.md section 7).
type Customer struct {
	// OrgID is the organization's opaque ID.
	OrgID string
	// DisplayName is the organization's name, for the invoice.
	DisplayName string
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
	// CustomerRef is the customer the event is about.
	CustomerRef string
}

// Event types.
const (
	// EventPaymentFailed means the customer stopped paying.
	EventPaymentFailed = "payment_failed"
	// EventPaymentRecovered means the customer paid again.
	EventPaymentRecovered = "payment_recovered"
	// EventPlanChanged means the customer changed plan at the provider.
	EventPlanChanged = "plan_changed"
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
