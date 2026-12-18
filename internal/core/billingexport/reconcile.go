package billingexport

import (
	"context"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// maxReportedMismatches bounds Report.Mismatches.
const maxReportedMismatches = 100

// Report compares usage_daily with the export ledger over the closed days
// of the lookback window (ADR-027 verification).
type Report struct {
	// From and To are the closed days compared.
	From, To time.Time
	// Days is the organization-days compared.
	Days int
	// Usage is the recipients accepted according to usage_daily.
	Usage int64
	// Exported is the recipients the ledger says were reported.
	Exported int64
	// Unexported is the recipients of days still owed to the provider.
	Unexported int64
	// Overexported is the recipients by which the ledger exceeds usage_daily.
	Overexported int64
	// DriftPPM is the absolute difference as parts per million of Usage.
	DriftPPM int64
	// Mismatches are the first days where usage and ledger differ.
	Mismatches []model.BillingBalance
}

// Reconcile compares every organization-day of the lookback window and
// updates the drift gauges. A healthy system shows only the days of the last
// aggregation lag and the current pass as Unexported.
func (e *Exporter) Reconcile(ctx context.Context) (Report, error) {
	from, to := e.window()
	report := Report{From: from, To: to}
	filter := model.BillingBalanceFilter{From: from, To: to, Limit: e.cfg.BatchSize}
	for {
		page, err := e.deps.Billing.ListBillingBalances(ctx, filter)
		if err != nil {
			return Report{}, fmt.Errorf("billingexport: reconcile: %w", err)
		}
		for i := range page {
			report.add(page[i])
		}
		if len(page) < filter.Limit {
			break
		}
		last := page[len(page)-1]
		filter.AfterOrg, filter.AfterDay = last.OrgID, last.Day
	}
	if report.Usage > 0 {
		report.DriftPPM = (report.Unexported + report.Overexported) * 1_000_000 / report.Usage
	}
	e.driftPPM.Store(report.DriftPPM)
	e.openUnits.Store(report.Unexported)
	return report, nil
}

func (r *Report) add(balance model.BillingBalance) {
	r.Days++
	r.Usage += balance.Usage
	r.Exported += balance.Exported
	switch open := balance.Open(); {
	case open > 0:
		r.Unexported += open
	case open < 0:
		r.Overexported -= open
	default:
		return
	}
	if len(r.Mismatches) < maxReportedMismatches {
		r.Mismatches = append(r.Mismatches, balance)
	}
}
