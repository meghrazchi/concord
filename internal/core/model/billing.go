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
