//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr.
package postgres

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

var _ ports.OrganizationPurgeStore = (*view)(nil)

// organizationOf converts the row every organization query returns.
func organizationOf(row storedb.GetOrganizationRow) model.Organization {
	org := model.Organization{
		ID: toOrgID(row.ID), Slug: row.Slug, Name: row.Name, TrustTier: model.TrustTier(row.TrustTier),
		DailySendQuota: int(row.DailySendQuota), Plan: row.Plan, CreatedAt: utc(row.CreatedAt), TxBodyPurgeDays: int(row.TxBodyPurgeDays),
	}
	if row.SuspendedAt != nil {
		org.SuspendedAt = utc(*row.SuspendedAt)
	}
	if row.SuspensionCode != nil {
		org.SuspensionCode = model.SuspensionCode(*row.SuspensionCode)
	}
	if row.TrustTierBeforeSuspension != nil {
		org.TrustTierBeforeSuspension = model.TrustTier(*row.TrustTierBeforeSuspension)
	}
	if row.DeletedAt != nil {
		org.DeletedAt = utc(*row.DeletedAt)
	}
	return org
}

// changeOrganization runs one lifecycle statement that returns the changed
// organization row; no row is ErrNotFound.
func (v *view) changeOrganization(ctx context.Context, op string, id model.OrgID, change func(q *storedb.Queries, org uuid.UUID) (storedb.GetOrganizationRow, error)) (model.Organization, error) {
	u, err := orgUUID(id)
	if err != nil {
		return model.Organization{}, notFound("organization")
	}
	var row storedb.GetOrganizationRow
	err = v.tenantCall(ctx, op, id, true, func(q *storedb.Queries) error {
		var err error
		row, err = change(q, u)
		return err
	})
	if err != nil {
		return model.Organization{}, err
	}
	return organizationOf(row), nil
}

// UpdateOrganization implements ports.OrganizationStore.
func (v *view) UpdateOrganization(ctx context.Context, id model.OrgID, update model.OrganizationUpdate) (model.Organization, error) {
	params := storedb.UpdateOrganizationParams{}
	if update.Name != nil {
		name := strings.TrimSpace(*update.Name)
		if name == "" || utf8.RuneCountInString(name) > model.MaxOrganizationNameLen {
			return model.Organization{}, model.Invalid("name", "must be 1 to 100 characters")
		}
		params.Name = &name
	}
	if update.TxBodyPurgeDays != nil {
		if !model.ValidTxBodyPurgeDays(*update.TxBodyPurgeDays) {
			return model.Organization{}, model.Invalid("tx_body_purge_days", "must be between 0 and 90")
		}
		days := int16(*update.TxBodyPurgeDays) //nolint:gosec // G115: validated to 0 to 90 above.
		params.TxBodyPurgeDays = &days
	}
	return v.changeOrganization(ctx, "update organization", id, func(q *storedb.Queries, org uuid.UUID) (storedb.GetOrganizationRow, error) {
		params.ID = org
		row, err := q.UpdateOrganization(ctx, params)
		return storedb.GetOrganizationRow(row), err
	})
}

// SuspendOrganization implements ports.OrganizationStore.
func (v *view) SuspendOrganization(ctx context.Context, id model.OrgID, code model.SuspensionCode, at time.Time) (model.Organization, error) {
	if !code.Valid() {
		return model.Organization{}, model.Invalid("code", "unknown suspension code")
	}
	if err := requireTime("at", at); err != nil {
		return model.Organization{}, err
	}
	return v.changeOrganization(ctx, "suspend organization", id, func(q *storedb.Queries, org uuid.UUID) (storedb.GetOrganizationRow, error) {
		row, err := q.SuspendOrganization(ctx, storedb.SuspendOrganizationParams{ID: org, At: at, Code: string(code)})
		return storedb.GetOrganizationRow(row), err
	})
}

// ResumeOrganization implements ports.OrganizationStore.
func (v *view) ResumeOrganization(ctx context.Context, id model.OrgID) (model.Organization, error) {
	return v.changeOrganization(ctx, "resume organization", id, func(q *storedb.Queries, org uuid.UUID) (storedb.GetOrganizationRow, error) {
		row, err := q.ResumeOrganization(ctx, org)
		return storedb.GetOrganizationRow(row), err
	})
}

// MarkOrganizationDeleted implements ports.OrganizationStore.
func (v *view) MarkOrganizationDeleted(ctx context.Context, id model.OrgID, at time.Time) (model.Organization, error) {
	if err := requireTime("at", at); err != nil {
		return model.Organization{}, err
	}
	return v.changeOrganization(ctx, "delete organization", id, func(q *storedb.Queries, org uuid.UUID) (storedb.GetOrganizationRow, error) {
		row, err := q.MarkOrganizationDeleted(ctx, storedb.MarkOrganizationDeletedParams{ID: org, At: at})
		return storedb.GetOrganizationRow(row), err
	})
}

// RestoreOrganization implements ports.OrganizationStore.
func (v *view) RestoreOrganization(ctx context.Context, id model.OrgID) (model.Organization, error) {
	return v.changeOrganization(ctx, "restore organization", id, func(q *storedb.Queries, org uuid.UUID) (storedb.GetOrganizationRow, error) {
		row, err := q.RestoreOrganization(ctx, org)
		return storedb.GetOrganizationRow(row), err
	})
}

// ListPurgeableOrganizations implements ports.OrganizationPurgeStore through
// the SECURITY DEFINER concord_list_purgeable_organizations.
func (v *view) ListPurgeableOrganizations(ctx context.Context, deletedBefore time.Time, limit int) ([]model.OrgID, error) {
	if limit <= 0 {
		return nil, model.Invalid("limit", "must be positive")
	}
	if err := requireTime("deleted_before", deletedBefore); err != nil {
		return nil, err
	}
	var rows []uuid.UUID
	err := v.platformCall(ctx, "list purgeable organizations", false, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ListPurgeableOrganizations(ctx, storedb.ListPurgeableOrganizationsParams{
			DeletedBefore: deletedBefore, RowLimit: int64(min(limit, ports.MaxOrganizationPurgeBatch)),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	ids := make([]model.OrgID, len(rows))
	for i, row := range rows {
		ids[i] = toOrgID(row)
	}
	return ids, nil
}

// ListBodies implements ports.OrganizationPurgeStore.
func (v *view) ListBodies(ctx context.Context, id model.OrgID, limit int) ([]model.PurgeCandidate, error) {
	if limit <= 0 {
		return nil, model.Invalid("limit", "must be positive")
	}
	u, err := orgUUID(id)
	if err != nil {
		return nil, notFound("organization")
	}
	var rows []storedb.ListOrganizationBodiesRow
	err = v.tenantCall(ctx, "list organization bodies", id, false, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ListOrganizationBodies(ctx, storedb.ListOrganizationBodiesParams{OrgID: u, RowLimit: int64(min(limit, ports.MaxPurgeBatch))})
		return err
	})
	if err != nil {
		return nil, err
	}
	bodies := make([]model.PurgeCandidate, 0, len(rows))
	for _, row := range rows {
		if row.BlobKey == nil {
			continue
		}
		bodies = append(bodies, model.PurgeCandidate{
			OrgID: id, MessageID: model.NewMessageID(model.UUID(row.ID)), Stream: model.Stream(row.Stream), BlobKey: *row.BlobKey,
		})
	}
	return bodies, nil
}

// PurgeOrganization implements ports.OrganizationPurgeStore through the
// SECURITY DEFINER concord_purge_and_record_organization.
func (v *view) PurgeOrganization(ctx context.Context, id model.OrgID, deletedBefore time.Time) (bool, error) {
	if err := requireTime("deleted_before", deletedBefore); err != nil {
		return false, err
	}
	u, err := orgUUID(id)
	if err != nil {
		return false, nil //nolint:nilerr // a malformed ID names no organization: nothing was purged.
	}
	var purged bool
	err = v.platformCall(ctx, "purge organization", true, func(q *storedb.Queries) error {
		var err error
		purged, err = q.PurgeOrganization(ctx, storedb.PurgeOrganizationParams{OrgID: u, DeletedBefore: deletedBefore})
		return err
	})
	return purged, err
}

// ListPurgedOrganizations implements ports.OrganizationPurgeStore through
// the SECURITY DEFINER concord_list_purged_organizations.
func (v *view) ListPurgedOrganizations(ctx context.Context, limit int) ([]model.OrgID, error) {
	if limit <= 0 {
		return nil, model.Invalid("limit", "must be positive")
	}
	var rows []uuid.UUID
	err := v.platformCall(ctx, "list purged organizations", false, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ListPurgedOrganizations(ctx, int64(min(limit, ports.MaxOrganizationPurgeBatch)))
		return err
	})
	if err != nil {
		return nil, err
	}
	ids := make([]model.OrgID, len(rows))
	for i, row := range rows {
		ids[i] = toOrgID(row)
	}
	return ids, nil
}

// CompleteOrganizationCleanup implements ports.OrganizationPurgeStore
// through the SECURITY DEFINER concord_complete_organization_cleanup.
func (v *view) CompleteOrganizationCleanup(ctx context.Context, id model.OrgID) (bool, error) {
	u, err := orgUUID(id)
	if err != nil {
		return false, nil //nolint:nilerr // a malformed ID names no purged organization.
	}
	var completed bool
	err = v.platformCall(ctx, "complete organization cleanup", true, func(q *storedb.Queries) error {
		var err error
		completed, err = q.CompleteOrganizationCleanup(ctx, u)
		return err
	})
	return completed, err
}

// SetOrganizationPlan implements ports.OrganizationStore.
func (v *view) SetOrganizationPlan(ctx context.Context, id model.OrgID, plan string) (model.Organization, error) {
	if plan == "" || len(plan) > model.MaxPlanNameLen {
		return model.Organization{}, model.Invalid("plan", "must be 1 to 32 characters")
	}
	return v.changeOrganization(ctx, "set organization plan", id, func(q *storedb.Queries, org uuid.UUID) (storedb.GetOrganizationRow, error) {
		row, err := q.SetOrganizationPlan(ctx, storedb.SetOrganizationPlanParams{ID: org, Plan: plan})
		return storedb.GetOrganizationRow(row), err
	})
}
