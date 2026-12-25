package model

import (
	"fmt"
	"time"
)

// BillingMetricRecipientsAccepted is the billed counter: recipients accepted
// at intake (usage_daily.accepted summed over the streams of a day).
const BillingMetricRecipientsAccepted = "recipients_accepted"

// MaxBillingBalancePage bounds one ListBillingBalances call.
const MaxBillingBalancePage = 1000

// BillingBalance compares, for one organization and UTC day, what the usage
// record holds with what the export ledger says was reported.
type BillingBalance struct {
	// OrgID is the organization.
	OrgID OrgID
	// Day is the UTC day.
	Day time.Time
	// Usage is the recipients accepted that day, all streams.
	Usage int64
	// Exported is the sum of the ledger's quantities for the day.
	Exported int64
	// Revisions is the number of ledger rows for the day.
	Revisions int
}

// Open is the quantity still to report: positive when usage grew after the
// last report, negative when the ledger holds more than the usage record
// (which an exporter must never silently "fix").
func (b BillingBalance) Open() int64 { return b.Usage - b.Exported }

// BillingBalanceFilter selects balances.
type BillingBalanceFilter struct {
	// From and To are the first and last UTC day, inclusive.
	From, To time.Time
	// OnlyOpen keeps the days whose usage differs from the ledger.
	OnlyOpen bool
	// AfterOrg and AfterDay are the keyset cursor: the last row of the
	// previous page (zero for the first page).
	AfterOrg OrgID
	AfterDay time.Time
	// Limit is the page size, 1 to MaxBillingBalancePage.
	Limit int
}

// Validate checks the filter. Errors: ErrInvalid naming the field.
func (f BillingBalanceFilter) Validate() error {
	switch {
	case f.From.IsZero() || f.To.IsZero():
		return Invalid("range", "from and to are required")
	case f.To.Before(f.From):
		return Invalid("range", "to must not be before from")
	case f.Limit < 1 || f.Limit > MaxBillingBalancePage:
		return Invalid("limit", fmt.Sprintf("must be between 1 and %d", MaxBillingBalancePage))
	}
	return nil
}

// BillingExport is one ledger row: a quantity reported to the provider.
type BillingExport struct {
	// Day is the UTC day of the usage.
	Day time.Time
	// Metric is BillingMetricRecipientsAccepted.
	Metric string
	// Revision is 1 for the first report of the day, then one more for each
	// correction.
	Revision int
	// Quantity is the amount reported (positive).
	Quantity int64
	// IdempotencyKey identifies the report at the provider.
	IdempotencyKey string
	// Provider is the driver that took the report.
	Provider string
	// ExportedAt is when it was reported.
	ExportedAt time.Time
}

// Validate checks the row. Errors: ErrInvalid naming the field.
func (e BillingExport) Validate() error {
	switch {
	case e.Day.IsZero():
		return Invalid("day", "is required")
	case e.Metric != BillingMetricRecipientsAccepted:
		return Invalid("metric", "unknown metric")
	case e.Revision < 1:
		return Invalid("revision", "must be at least 1")
	case e.Quantity <= 0:
		return Invalid("quantity", "must be positive")
	case e.IdempotencyKey == "" || e.Provider == "":
		return Invalid("export", "idempotency key and provider are required")
	case e.ExportedAt.IsZero():
		return Invalid("exported_at", "is required")
	}
	return nil
}

// Payment states of an organization whose payment failed (ADR-027 addendum
// 2026-12-16). An organization whose payments are fine has no state.
const (
	// PaymentStateGrace means a payment failed and the organization keeps
	// sending until the grace period ends.
	PaymentStateGrace = "grace"
	// PaymentStateRestricted means the grace period ended and the core moved
	// the organization to the restricted plan.
	PaymentStateRestricted = "restricted"
)

// maxPaymentStatePlanLength is the longest plan name a payment state remembers.
const maxPaymentStatePlanLength = MaxPlanNameLen

// BillingPaymentState is what the core remembers about an organization whose
// payment failed: when the failure counts from, which plan to give back when
// it pays, and whether the restriction applies yet.
type BillingPaymentState struct {
	// OrgID is the organization (set by the list read).
	OrgID OrgID
	// Status is PaymentStateGrace or PaymentStateRestricted.
	Status string
	// FailedAt is when the failure counts from: the time the core learned of
	// it, or the due date of an invoice with net terms, whichever is later.
	FailedAt time.Time
	// PreviousPlan is the plan to restore when the customer pays; empty when
	// the organization had none (the default plan is restored).
	PreviousPlan string
	// RestrictedAt is when the core restricted the organization; zero while
	// in grace.
	RestrictedAt time.Time
}

// Validate checks the state. Errors: ErrInvalid naming the field.
func (s BillingPaymentState) Validate() error {
	switch {
	case s.Status != PaymentStateGrace && s.Status != PaymentStateRestricted:
		return Invalid("status", "must be grace or restricted")
	case s.FailedAt.IsZero():
		return Invalid("failed_at", "is required")
	case len(s.PreviousPlan) > maxPaymentStatePlanLength:
		return Invalid("previous_plan", "is too long")
	case s.Status == PaymentStateRestricted && s.RestrictedAt.IsZero():
		return Invalid("restricted_at", "is required for a restricted state")
	}
	return nil
}

// GraceEnds is when the grace period ends given its length in days.
func (s BillingPaymentState) GraceEnds(graceDays int) time.Time {
	return s.FailedAt.AddDate(0, 0, graceDays)
}

// PlanChange is one change of an organization's plan, published as the
// plan.changed webhook.
type PlanChange struct {
	// OrgID is the organization.
	OrgID OrgID
	// From and To are the plan names before and after. From is empty for an
	// organization that had no plan.
	From, To string
	// At is when the change was made.
	At time.Time
}

// BillingCustomer is an organization's customer at the billing provider.
type BillingCustomer struct {
	// OrgID is the organization.
	OrgID OrgID
	// Ref is the provider's opaque reference.
	Ref string
}
