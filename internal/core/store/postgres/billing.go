//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr.
package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

var _ ports.BillingStore = (*view)(nil)

// balanceJSON is one element of the array concord_list_billing_balances
// returns.
type balanceJSON struct {
	OrgID     uuid.UUID `json:"org_id"`
	Day       string    `json:"day"`
	Usage     int64     `json:"usage"`
	Exported  int64     `json:"exported"`
	Revisions int       `json:"revisions"`
}

// ListBillingBalances implements ports.BillingStore through the SECURITY
// DEFINER concord_list_billing_balances.
func (v *view) ListBillingBalances(ctx context.Context, filter model.BillingBalanceFilter) ([]model.BillingBalance, error) {
	if err := filter.Validate(); err != nil {
		return nil, err
	}
	afterOrg := uuid.Nil
	if filter.AfterOrg != "" {
		var err error
		if afterOrg, err = orgUUID(filter.AfterOrg); err != nil {
			return nil, model.Invalid("after_org", "is not an organization ID")
		}
	}
	afterDay := filter.AfterDay
	if afterDay.IsZero() {
		afterDay = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	var raw []byte
	err := v.platformCall(ctx, "list billing balances", false, func(q *storedb.Queries) error {
		var err error
		raw, err = q.ListBillingBalances(ctx, storedb.ListBillingBalancesParams{
			FromDay: pgtype.Date{Time: filter.From, Valid: true}, ToDay: pgtype.Date{Time: filter.To, Valid: true},
			OnlyOpen: filter.OnlyOpen, AfterOrg: afterOrg, AfterDay: pgtype.Date{Time: afterDay, Valid: true},
			RowLimit: int64(filter.Limit),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	var rows []balanceJSON
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("postgres: list billing balances: decode: %w", err)
	}
	out := make([]model.BillingBalance, len(rows))
	for i := range rows {
		day, err := time.Parse(time.DateOnly, rows[i].Day)
		if err != nil {
			return nil, fmt.Errorf("postgres: list billing balances: day %q: %w", rows[i].Day, err)
		}
		out[i] = model.BillingBalance{
			OrgID: toOrgID(rows[i].OrgID), Day: day.UTC(), Usage: rows[i].Usage, Exported: rows[i].Exported, Revisions: rows[i].Revisions,
		}
	}
	return out, nil
}

// RecordBillingExport implements ports.BillingStore.
func (v *view) RecordBillingExport(ctx context.Context, orgID model.OrgID, export model.BillingExport) (bool, error) {
	org, err := orgUUID(orgID)
	if err != nil {
		return false, notFound("organization")
	}
	if err := export.Validate(); err != nil {
		return false, err
	}
	var inserted int64
	err = v.tenantCall(ctx, "record billing export", orgID, true, func(q *storedb.Queries) error {
		var err error
		inserted, err = q.RecordBillingExport(ctx, storedb.RecordBillingExportParams{
			OrgID: org, UsageDay: pgtype.Date{Time: model.UTCDay(export.Day), Valid: true}, Metric: export.Metric,
			Revision: int32(export.Revision), //nolint:gosec // G115: a revision is a small count.
			Quantity: export.Quantity, IdempotencyKey: export.IdempotencyKey, Provider: export.Provider, ExportedAt: export.ExportedAt,
		})
		return err
	})
	if err != nil {
		return false, err
	}
	return inserted == 1, nil
}

// GetBillingCustomer implements ports.BillingStore.
func (v *view) GetBillingCustomer(ctx context.Context, orgID model.OrgID) (string, error) {
	org, err := orgUUID(orgID)
	if err != nil {
		return "", notFound("organization")
	}
	var ref string
	err = v.tenantCall(ctx, "get billing customer", orgID, false, func(q *storedb.Queries) error {
		var err error
		ref, err = q.GetBillingCustomer(ctx, org)
		return err
	})
	return ref, err
}

// SetBillingCustomer implements ports.BillingStore.
func (v *view) SetBillingCustomer(ctx context.Context, orgID model.OrgID, customerRef, provider string, syncedAt time.Time) error {
	org, err := orgUUID(orgID)
	if err != nil {
		return notFound("organization")
	}
	if customerRef == "" || provider == "" {
		return model.Invalid("customer", "reference and provider are required")
	}
	if err := requireTime("at", syncedAt); err != nil {
		return err
	}
	return v.tenantCall(ctx, "set billing customer", orgID, true, func(q *storedb.Queries) error {
		return q.UpsertBillingCustomer(ctx, storedb.UpsertBillingCustomerParams{
			OrgID: org, CustomerRef: customerRef, Provider: provider, SyncedAt: syncedAt,
		})
	})
}
