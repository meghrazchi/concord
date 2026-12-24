//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr.
package postgres

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

func exportUUID(id model.PrivacyExportID) (uuid.UUID, error) {
	return lookupUUID(id, func(id model.PrivacyExportID) (model.UUID, error) { return id.UUID() }, "export")
}

func optionalUser(id model.UserID) (*uuid.UUID, error) {
	return optionalUUID(id, parseUser)
}

func toPrivacyExport(row storedb.PrivacyExport) model.PrivacyExport {
	export := model.PrivacyExport{
		ID: model.NewPrivacyExportID(model.UUID(row.ID)), OrgID: toOrgID(row.OrgID), Subject: model.ExportSubject(row.Subject),
		SubjectUserID: optionalUserID(row.SubjectUserID), RequestedBy: row.RequestedBy, Status: model.ExportStatus(row.Status),
		BlobKey: derefString(row.BlobKey), SizeBytes: row.SizeBytes, Attempts: int(row.Attempts), LeaseUntil: utc(row.LeaseUntil),
		FailureCode: derefString(row.FailureCode), CreatedAt: utc(row.CreatedAt),
		CompletedAt: optionalTime(row.CompletedAt), ExpiresAt: optionalTime(row.ExpiresAt),
	}
	return export
}

// CreatePrivacyExport implements ports.PrivacyStore.
func (v *view) CreatePrivacyExport(ctx context.Context, orgID model.OrgID, export model.PrivacyExport) (model.PrivacyExport, error) {
	if export.ID == "" || orgID == "" || export.OrgID != orgID || !export.Subject.Valid() || export.Status != model.ExportPending {
		return model.PrivacyExport{}, model.Invalid("export", "a pending export of the tenant with a known subject is required")
	}
	if err := requireTime("created_at", export.CreatedAt); err != nil {
		return model.PrivacyExport{}, err
	}
	id, err := exportUUID(export.ID)
	if err != nil {
		return model.PrivacyExport{}, err
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return model.PrivacyExport{}, err
	}
	user, err := optionalUser(export.SubjectUserID)
	if err != nil {
		return model.PrivacyExport{}, err
	}
	var row storedb.PrivacyExport
	err = v.tenantCall(ctx, "create privacy export", orgID, true, func(queries *storedb.Queries) error {
		if err := requireOrganization(ctx, queries, org); err != nil {
			return err
		}
		created, err := queries.CreatePrivacyExport(ctx, storedb.CreatePrivacyExportParams{
			ID: id, OrgID: org, Subject: string(export.Subject), SubjectUserID: user, RequestedBy: export.RequestedBy,
			CreatedAt: export.CreatedAt,
		})
		if err != nil {
			return err
		}
		if created == 0 {
			row, err = queries.GetPendingPrivacyExport(ctx, storedb.GetPendingPrivacyExportParams{OrgID: org, Subject: string(export.Subject), SubjectUserID: user})
			return err
		}
		row, err = queries.GetPrivacyExport(ctx, storedb.GetPrivacyExportParams{OrgID: org, ID: id})
		return err
	})
	if err != nil {
		return model.PrivacyExport{}, err
	}
	return toPrivacyExport(row), nil
}

// GetPrivacyExport implements ports.PrivacyStore.
func (v *view) GetPrivacyExport(ctx context.Context, orgID model.OrgID, exportID model.PrivacyExportID) (model.PrivacyExport, error) {
	id, err := exportUUID(exportID)
	if err != nil {
		return model.PrivacyExport{}, err
	}
	org, err := orgParam(orgID)
	if err != nil {
		return model.PrivacyExport{}, err
	}
	var row storedb.PrivacyExport
	err = v.tenantCall(ctx, "get privacy export", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetPrivacyExport(ctx, storedb.GetPrivacyExportParams{OrgID: org, ID: id})
		return err
	})
	if err != nil {
		return model.PrivacyExport{}, err
	}
	return toPrivacyExport(row), nil
}

// ListPrivacyExports implements ports.PrivacyStore.
func (v *view) ListPrivacyExports(ctx context.Context, orgID model.OrgID, visible model.ExportVisibility, page model.PageRequest) (model.Page[model.PrivacyExport], error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.Page[model.PrivacyExport]{}, err
	}
	user, err := optionalUser(visible.UserID)
	if err != nil {
		return model.Page[model.PrivacyExport]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.PrivacyExport]{}, err
	}
	var rows []storedb.PrivacyExport
	err = v.tenantCall(ctx, "list privacy exports", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListPrivacyExports(ctx, storedb.ListPrivacyExportsParams{
			OrgID: org, IncludeOrganization: visible.Organization, SubjectUserID: user, BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.PrivacyExport]{}, err
	}
	return finishPage(rows, page, func(r storedb.PrivacyExport) cursor { return cursor{r.CreatedAt, r.ID} }, toPrivacyExport), nil
}

// ClaimPrivacyExports implements ports.PrivacyStore.
func (v *view) ClaimPrivacyExports(ctx context.Context, now, leaseUntil time.Time, limit int) ([]model.PrivacyExport, error) {
	if limit <= 0 {
		return nil, model.Invalid("limit", "must be positive")
	}
	var rows []storedb.PrivacyExport
	err := v.platformCall(ctx, "claim privacy exports", true, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ClaimPrivacyExports(ctx, storedb.ClaimPrivacyExportsParams{ClaimedAt: now, LeaseUntil: leaseUntil, RowLimit: int64(limit)})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.PrivacyExport, len(rows))
	for i := range rows {
		out[i] = toPrivacyExport(rows[i])
	}
	return out, nil
}

// FinishPrivacyExport implements ports.PrivacyStore.
func (v *view) FinishPrivacyExport(ctx context.Context, orgID model.OrgID, export model.PrivacyExport) (bool, error) {
	id, err := exportUUID(export.ID)
	if err != nil {
		return false, err
	}
	org, err := orgParam(orgID)
	if err != nil {
		return false, err
	}
	var written int64
	err = v.tenantCall(ctx, "finish privacy export", orgID, true, func(q *storedb.Queries) error {
		written, err = q.FinishPrivacyExport(ctx, storedb.FinishPrivacyExportParams{
			OrgID: org, ID: id, Status: string(export.Status), BlobKey: nullString(export.BlobKey), SizeBytes: export.SizeBytes,
			CompletedAt: nullTime(export.CompletedAt), ExpiresAt: nullTime(export.ExpiresAt),
			FailureCode: nullString(export.FailureCode), LeaseUntil: export.LeaseUntil, Attempts: int64(export.Attempts),
		})
		return err
	})
	if err != nil {
		return false, err
	}
	return written > 0, nil
}
