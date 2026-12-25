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
			Revision: int64(export.Revision),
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

// paymentStateJSON is one element of the array
// concord_list_billing_payment_states returns.
type paymentStateJSON struct {
	OrgID        uuid.UUID  `json:"org_id"`
	Status       string     `json:"status"`
	FailedAt     time.Time  `json:"failed_at"`
	PreviousPlan string     `json:"previous_plan"`
	RestrictedAt *time.Time `json:"restricted_at"`
}

// FindBillingCustomerOrg implements ports.BillingStore through the SECURITY
// DEFINER concord_find_billing_customer_org.
func (v *view) FindBillingCustomerOrg(ctx context.Context, provider, customerRef string) (model.OrgID, error) {
	if provider == "" || customerRef == "" {
		return "", model.Invalid("customer", "provider and reference are required")
	}
	var found uuid.UUID
	err := v.platformCall(ctx, "find billing customer org", false, func(q *storedb.Queries) error {
		var err error
		found, err = q.FindBillingCustomerOrg(ctx, storedb.FindBillingCustomerOrgParams{Provider: provider, CustomerRef: customerRef})
		return err
	})
	if err != nil {
		return "", err
	}
	return toOrgID(found), nil
}

// GetBillingPaymentState implements ports.BillingStore.
func (v *view) GetBillingPaymentState(ctx context.Context, orgID model.OrgID) (model.BillingPaymentState, error) {
	org, err := orgUUID(orgID)
	if err != nil {
		return model.BillingPaymentState{}, notFound("organization")
	}
	var row storedb.GetBillingPaymentStateRow
	err = v.tenantCall(ctx, "get billing payment state", orgID, false, func(q *storedb.Queries) error {
		var err error
		row, err = q.GetBillingPaymentState(ctx, org)
		return err
	})
	if err != nil {
		return model.BillingPaymentState{}, err
	}
	return model.BillingPaymentState{
		OrgID: orgID, Status: row.Status, FailedAt: row.FailedAt.UTC(), PreviousPlan: row.PreviousPlan, RestrictedAt: utcOrZero(row.RestrictedAt),
	}, nil
}

func utcOrZero(at *time.Time) time.Time {
	if at == nil {
		return time.Time{}
	}
	return at.UTC()
}

// PutBillingPaymentState implements ports.BillingStore.
func (v *view) PutBillingPaymentState(ctx context.Context, orgID model.OrgID, state model.BillingPaymentState) error {
	org, err := orgUUID(orgID)
	if err != nil {
		return notFound("organization")
	}
	if err := state.Validate(); err != nil {
		return err //nolint:wrapcheck // names the field
	}
	var restrictedAt *time.Time
	if !state.RestrictedAt.IsZero() {
		restrictedAt = &state.RestrictedAt
	}
	return v.tenantCall(ctx, "put billing payment state", orgID, true, func(q *storedb.Queries) error {
		return q.PutBillingPaymentState(ctx, storedb.PutBillingPaymentStateParams{
			OrgID: org, Status: state.Status, FailedAt: state.FailedAt, PreviousPlan: state.PreviousPlan,
			RestrictedAt: restrictedAt,
		})
	})
}

// DeleteBillingPaymentState implements ports.BillingStore.
func (v *view) DeleteBillingPaymentState(ctx context.Context, orgID model.OrgID) error {
	org, err := orgUUID(orgID)
	if err != nil {
		return notFound("organization")
	}
	return v.tenantCall(ctx, "delete billing payment state", orgID, true, func(q *storedb.Queries) error {
		return q.DeleteBillingPaymentState(ctx, org)
	})
}

// ListBillingPaymentStates implements ports.BillingStore through the SECURITY
// DEFINER concord_list_billing_payment_states.
func (v *view) ListBillingPaymentStates(ctx context.Context, status string, afterOrg model.OrgID, limit int) ([]model.BillingPaymentState, error) {
	if status != model.PaymentStateGrace && status != model.PaymentStateRestricted {
		return nil, model.Invalid("status", "must be grace or restricted")
	}
	if limit < 1 || limit > model.MaxBillingBalancePage {
		return nil, model.Invalid("limit", "is out of range")
	}
	after := uuid.Nil
	if afterOrg != "" {
		var err error
		if after, err = orgUUID(afterOrg); err != nil {
			return nil, model.Invalid("after_org", "is not an organization ID")
		}
	}
	var raw []byte
	err := v.platformCall(ctx, "list billing payment states", false, func(q *storedb.Queries) error {
		var err error
		raw, err = q.ListBillingPaymentStates(ctx, storedb.ListBillingPaymentStatesParams{Status: status, AfterOrg: after, RowLimit: int64(limit)})
		return err
	})
	if err != nil {
		return nil, err
	}
	var rows []paymentStateJSON
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("postgres: list billing payment states: decode: %w", err)
	}
	out := make([]model.BillingPaymentState, len(rows))
	for i := range rows {
		out[i] = model.BillingPaymentState{
			OrgID: toOrgID(rows[i].OrgID), Status: rows[i].Status, FailedAt: rows[i].FailedAt.UTC(),
			PreviousPlan: rows[i].PreviousPlan, RestrictedAt: utcOrZero(rows[i].RestrictedAt),
		}
	}
	return out, nil
}

// RecordBillingEvent implements ports.BillingStore.
func (v *view) RecordBillingEvent(ctx context.Context, provider, eventID string, receivedAt time.Time) (bool, error) {
	if provider == "" || eventID == "" {
		return false, model.Invalid("event", "provider and event ID are required")
	}
	if err := requireTime("at", receivedAt); err != nil {
		return false, err
	}
	var isNew bool
	err := v.platformCall(ctx, "record billing event", true, func(q *storedb.Queries) error {
		var err error
		isNew, err = q.RecordBillingEvent(ctx, storedb.RecordBillingEventParams{Provider: provider, EventID: eventID, ReceivedAt: receivedAt})
		return err
	})
	return isNew, err
}

// HasBillingEvent implements ports.BillingStore.
func (v *view) HasBillingEvent(ctx context.Context, provider, eventID string) (bool, error) {
	var seen bool
	err := v.platformCall(ctx, "has billing event", false, func(q *storedb.Queries) error {
		var err error
		seen, err = q.HasBillingEvent(ctx, storedb.HasBillingEventParams{Provider: provider, EventID: eventID})
		return err
	})
	return seen, err
}

// PruneBillingEvents implements ports.BillingStore.
func (v *view) PruneBillingEvents(ctx context.Context, before time.Time) (int64, error) {
	var removed int64
	err := v.platformCall(ctx, "prune billing events", true, func(q *storedb.Queries) error {
		var err error
		removed, err = q.PruneBillingEvents(ctx, before)
		return err
	})
	return removed, err
}

// billingListArguments checks the arguments of a cross-tenant billing list.
func billingListArguments(provider string, afterOrg model.OrgID, limit int) (uuid.UUID, error) {
	if provider == "" {
		return uuid.Nil, model.Invalid("provider", "is required")
	}
	if limit < 1 || limit > model.MaxBillingBalancePage {
		return uuid.Nil, model.Invalid("limit", "is out of range")
	}
	if afterOrg == "" {
		return uuid.Nil, nil
	}
	after, err := orgUUID(afterOrg)
	if err != nil {
		return uuid.Nil, model.Invalid("after_org", "is not an organization ID")
	}
	return after, nil
}

// ListUnprovisionedBillingOrganizations implements ports.BillingStore.
func (v *view) ListUnprovisionedBillingOrganizations(ctx context.Context, provider string, afterOrg model.OrgID, limit int) ([]model.OrgID, error) {
	after, err := billingListArguments(provider, afterOrg, limit)
	if err != nil {
		return nil, err
	}
	var raw []byte
	err = v.platformCall(ctx, "list unprovisioned billing organizations", false, func(q *storedb.Queries) error {
		var err error
		raw, err = q.ListUnprovisionedBillingOrganizations(ctx, storedb.ListUnprovisionedBillingOrganizationsParams{Provider: provider, AfterOrg: after, RowLimit: int64(limit)})
		return err
	})
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil, fmt.Errorf("postgres: list unprovisioned billing organizations: decode: %w", err)
	}
	out := make([]model.OrgID, len(ids))
	for i := range ids {
		out[i] = toOrgID(ids[i])
	}
	return out, nil
}

// ListCreditBillingCustomers implements ports.BillingStore.
func (v *view) ListCreditBillingCustomers(ctx context.Context, provider string, afterOrg model.OrgID, limit int) ([]model.BillingCustomer, error) {
	after, err := billingListArguments(provider, afterOrg, limit)
	if err != nil {
		return nil, err
	}
	var raw []byte
	err = v.platformCall(ctx, "list credit billing customers", false, func(q *storedb.Queries) error {
		var err error
		raw, err = q.ListCreditBillingCustomers(ctx, storedb.ListCreditBillingCustomersParams{Provider: provider, AfterOrg: after, RowLimit: int64(limit)})
		return err
	})
	if err != nil {
		return nil, err
	}
	var rows []struct {
		OrgID       uuid.UUID `json:"org_id"`
		CustomerRef string    `json:"customer_ref"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("postgres: list credit billing customers: decode: %w", err)
	}
	out := make([]model.BillingCustomer, len(rows))
	for i := range rows {
		out[i] = model.BillingCustomer{OrgID: toOrgID(rows[i].OrgID), Ref: rows[i].CustomerRef}
	}
	return out, nil
}
