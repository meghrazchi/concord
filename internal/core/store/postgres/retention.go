//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr.
package postgres

import (
	"context"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// ListPurgeableBodies implements ports.RetentionStore through the SECURITY
// DEFINER concord_list_purgeable_bodies, which reads across tenants and
// changes nothing.
func (v *view) ListPurgeableBodies(ctx context.Context, now time.Time, limit int) ([]model.PurgeCandidate, error) {
	if limit <= 0 {
		return nil, model.Invalid("limit", "must be positive")
	}
	if err := requireTime("now", now); err != nil {
		return nil, err
	}
	var rows []storedb.ListPurgeableBodiesRow
	err := v.platformCall(ctx, "list purgeable bodies", false, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ListPurgeableBodies(ctx, storedb.ListPurgeableBodiesParams{
			PurgeAt: now, RowLimit: int64(min(limit, ports.MaxPurgeBatch)),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.PurgeCandidate, len(rows))
	for i, r := range rows {
		out[i] = model.PurgeCandidate{
			OrgID: toOrgID(r.OrgID), MessageID: model.NewMessageID(model.UUID(r.MessageID)),
			Stream: model.Stream(r.Stream), BlobKey: r.BlobKey,
		}
	}
	return out, nil
}

// MarkBodyPurged implements ports.RetentionStore: one conditional update in
// a tenant transaction; when it matches nothing, the message either was
// purged already (nil) or does not exist (ErrNotFound).
func (v *view) MarkBodyPurged(ctx context.Context, orgID model.OrgID, id model.MessageID, blobKey string, now time.Time) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if blobKey == "" {
		return model.Invalid("blob_key", "is required")
	}
	if err := requireTime("now", now); err != nil {
		return err
	}
	org, msg, err := messageKey(orgID, id)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "mark body purged", orgID, true, func(q *storedb.Queries) error {
		n, err := q.MarkBodyPurged(ctx, storedb.MarkBodyPurgedParams{PurgedAt: now, OrgID: org, ID: msg, BlobKey: blobKey})
		if err != nil || n > 0 {
			return err
		}
		ok, err := q.MessageExists(ctx, storedb.MessageExistsParams{OrgID: org, ID: msg})
		if err != nil {
			return err
		}
		if !ok {
			return notFound("message")
		}
		return nil
	})
}
