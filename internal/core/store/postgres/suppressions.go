//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr.
package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// streamAll is the stream column value of model.StreamAll.
const streamAll = "all"

func streamColumn(s model.Stream) string {
	if s == model.StreamAll {
		return streamAll
	}
	return string(s)
}

func streamFromColumn(s string) model.Stream {
	if s == streamAll {
		return model.StreamAll
	}
	return model.Stream(s)
}

func toSuppression(id uuid.UUID, org *uuid.UUID, email, reason, stream string, detail *string, created time.Time) model.Suppression {
	return model.Suppression{
		ID:        model.NewSuppressionID(model.UUID(id)),
		OrgID:     toOptionalOrgID(org),
		Email:     email,
		Reason:    model.SuppressionReason(reason),
		Stream:    streamFromColumn(stream),
		Detail:    derefString(detail),
		CreatedAt: utc(created),
	}
}

// suppressionTenant is the org_id argument of a lookup: NULL for an empty
// orgID, which then matches platform-wide entries only.
func suppressionTenant(orgID model.OrgID) (*uuid.UUID, error) {
	return optionalUUID(orgID, model.OrgID.UUID)
}

func validSuppression(s *model.Suppression) error {
	if s.ID == "" || s.Email == "" {
		return model.Invalid("suppression", "id and email are required")
	}
	if !s.Reason.Valid() {
		return model.Invalid("reason", "unknown suppression reason")
	}
	return requireTime("created_at", s.CreatedAt)
}

// AddSuppression implements ports.SuppressionStore.
func (v *view) AddSuppression(ctx context.Context, orgID model.OrgID, suppression model.Suppression) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if orgID == "" || suppression.OrgID != orgID {
		return model.Invalid("suppression", "org_id must match the tenant")
	}
	if suppression.Stream != model.StreamAll && !suppression.Stream.Valid() {
		return model.Invalid("stream", "unknown stream")
	}
	if err := validSuppression(&suppression); err != nil {
		return err
	}
	id, err := fromModel(suppression.ID.UUID())
	if err != nil {
		return err
	}
	org, err := suppressionTenant(orgID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "add suppression", orgID, true, func(q *storedb.Queries) error {
		return q.AddSuppression(ctx, storedb.AddSuppressionParams{
			ID: id, OrgID: org, Email: suppression.Email, Reason: string(suppression.Reason), Stream: streamColumn(suppression.Stream),
			SourceDetail: nullString(suppression.Detail), CreatedAt: suppression.CreatedAt,
		})
	})
}

// FindSuppression implements ports.SuppressionStore.
func (v *view) FindSuppression(ctx context.Context, orgID model.OrgID, email string, stream model.Stream) (model.Suppression, error) {
	org, err := suppressionTenant(orgID)
	if err != nil {
		return model.Suppression{}, err
	}
	var row storedb.FindSuppressionRow
	err = v.tenantCall(ctx, "find suppression", orgID, false, func(q *storedb.Queries) error {
		row, err = q.FindSuppression(ctx, storedb.FindSuppressionParams{Email: email, OrgID: org, Stream: streamColumn(stream)})
		return err
	})
	if err != nil {
		return model.Suppression{}, err
	}
	return toSuppression(row.ID, row.OrgID, row.Email, row.Reason, row.Stream, row.SourceDetail, row.CreatedAt), nil
}

// FindSuppressions implements ports.SuppressionStore.
func (v *view) FindSuppressions(ctx context.Context, orgID model.OrgID, emails []string, stream model.Stream) (map[string]model.Suppression, error) {
	if len(emails) > ports.MaxSuppressionLookup {
		return nil, model.Invalid("emails", fmt.Sprintf("at most %d addresses", ports.MaxSuppressionLookup))
	}
	out := make(map[string]model.Suppression)
	if len(emails) == 0 {
		return out, v.live(ctx)
	}
	org, err := suppressionTenant(orgID)
	if err != nil {
		return nil, err
	}
	var rows []storedb.FindSuppressionsRow
	err = v.tenantCall(ctx, "find suppressions", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.FindSuppressions(ctx, storedb.FindSuppressionsParams{Emails: emails, OrgID: org, Stream: streamColumn(stream)})
		return err
	})
	if err != nil {
		return nil, err
	}
	for i := range rows {
		r := &rows[i]
		out[r.Lookup] = toSuppression(r.ID, r.OrgID, r.Email, r.Reason, r.Stream, r.SourceDetail, r.CreatedAt)
	}
	return out, nil
}

// RemoveSuppression implements ports.SuppressionStore.
func (v *view) RemoveSuppression(ctx context.Context, orgID model.OrgID, email string, stream model.Stream) error {
	if orgID == "" {
		if err := v.live(ctx); err != nil {
			return err
		}
		return notFound("suppression") // platform-wide entries have their own method
	}
	org, err := suppressionTenant(orgID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "remove suppression", orgID, true, func(q *storedb.Queries) error {
		n, err := q.RemoveSuppression(ctx, storedb.RemoveSuppressionParams{OrgID: org, Email: email, Stream: streamColumn(stream)})
		if err == nil && n == 0 {
			return notFound("suppression")
		}
		return err
	})
}

// ListSuppressions implements ports.SuppressionStore.
func (v *view) ListSuppressions(ctx context.Context, orgID model.OrgID, filter model.SuppressionFilter, page model.PageRequest) (model.Page[model.Suppression], error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.Page[model.Suppression]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.Suppression]{}, err
	}
	var rows []storedb.ListSuppressionsRow
	err = v.tenantCall(ctx, "list suppressions", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListSuppressions(ctx, storedb.ListSuppressionsParams{
			OrgID: &org, Reason: string(filter.Reason), BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.Suppression]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.ListSuppressionsRow) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r storedb.ListSuppressionsRow) model.Suppression {
			return toSuppression(r.ID, r.OrgID, r.Email, r.Reason, r.Stream, r.SourceDetail, r.CreatedAt)
		}), nil
}

// AddGlobalSuppression implements ports.SuppressionStore through the
// SECURITY DEFINER concord_add_global_suppression, which refuses to run
// inside a tenant transaction.
func (v *view) AddGlobalSuppression(ctx context.Context, suppression model.Suppression) error {
	if err := v.live(ctx); err != nil {
		return err
	}
	if v.tx != nil {
		return notFound("organization")
	}
	if suppression.OrgID != "" || suppression.Stream != model.StreamAll {
		return model.Invalid("suppression", "platform-wide entries have no org_id and cover every stream")
	}
	if err := validSuppression(&suppression); err != nil {
		return err
	}
	id, err := fromModel(suppression.ID.UUID())
	if err != nil {
		return err
	}
	return v.platformCall(ctx, "add global suppression", true, func(q *storedb.Queries) error {
		n, err := q.AddGlobalSuppression(ctx, storedb.AddGlobalSuppressionParams{
			ID: id, Email: suppression.Email, Reason: string(suppression.Reason), SourceDetail: nullString(suppression.Detail), CreatedAt: suppression.CreatedAt,
		})
		if err == nil && n == 0 {
			return notFound("organization")
		}
		return err
	})
}

// RemoveGlobalSuppression implements ports.SuppressionStore.
func (v *view) RemoveGlobalSuppression(ctx context.Context, email string) error {
	if err := v.live(ctx); err != nil {
		return err
	}
	if v.tx != nil {
		return notFound("organization")
	}
	return v.platformCall(ctx, "remove global suppression", true, func(q *storedb.Queries) error {
		n, err := q.RemoveGlobalSuppression(ctx, email)
		if err == nil && n == 0 {
			return notFound("suppression")
		}
		return err
	})
}
