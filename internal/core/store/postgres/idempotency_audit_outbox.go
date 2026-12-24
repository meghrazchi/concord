//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// reserveAttempts bounds Reserve's retries when the record it conflicted with
// disappears (released) before it could be read.
const reserveAttempts = 3

func toIdempotencyRecord(r *storedb.IdempotencyKey) model.IdempotencyRecord {
	rec := model.IdempotencyRecord{
		OrgID: toOrgID(r.OrgID), Operation: r.Operation, Key: r.IdemKey,
		State: model.IdempotencyState(r.State), ResourceID: derefString(r.ResourceID), Response: r.Response,
		CreatedAt: utc(r.CreatedAt), ExpiresAt: utc(r.ExpiresAt),
	}
	copy(rec.RequestHash[:], r.RequestHash)
	return rec
}

// Reserve implements ports.IdempotencyStore with one atomic upsert: it
// inserts the reservation, or takes over a record that expired at now; when
// a live record holds the key it is read and returned.
func (v *view) Reserve(ctx context.Context, orgID model.OrgID, operation, key string, hash model.RequestHash, now time.Time, lease time.Duration) (model.IdempotencyRecord, bool, error) {
	if operation == "" || key == "" || lease <= 0 {
		return model.IdempotencyRecord{}, false, model.Invalid("idempotency_key", "operation, key and a positive lease are required")
	}
	if err := requireTime("now", now); err != nil {
		return model.IdempotencyRecord{}, false, err
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return model.IdempotencyRecord{}, false, err
	}
	var (
		row      storedb.IdempotencyKey
		reserved bool
	)
	err = v.tenantCall(ctx, "reserve idempotency key", orgID, true, func(queries *storedb.Queries) error {
		for range reserveAttempts {
			row, err = queries.ReserveIdempotencyKey(ctx, storedb.ReserveIdempotencyKeyParams{
				OrgID: org, Operation: operation, IdemKey: key, RequestHash: hash[:], ReservedAt: now, ExpiresAt: now.Add(lease),
			})
			if err == nil {
				reserved = true
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			row, err = queries.GetIdempotencyKey(ctx, storedb.GetIdempotencyKeyParams{OrgID: org, Operation: operation, IdemKey: key})
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		return fmt.Errorf("reserve: key contended: %w", model.ErrUnavailable)
	})
	if err != nil {
		return model.IdempotencyRecord{}, false, err
	}
	rec := toIdempotencyRecord(&row)
	if !reserved && rec.RequestHash != hash {
		return model.IdempotencyRecord{}, false, model.ErrIdempotencyConflict
	}
	return rec, reserved, nil
}

// heldReservation checks reservation against orgID and returns the stored
// record if that exact reservation still holds the key.
func heldReservation(ctx context.Context, q *storedb.Queries, res *model.IdempotencyRecord) (model.IdempotencyRecord, error) {
	org, err := orgUUID(res.OrgID)
	if err != nil {
		return model.IdempotencyRecord{}, err
	}
	row, err := q.GetIdempotencyKey(ctx, storedb.GetIdempotencyKeyParams{OrgID: org, Operation: res.Operation, IdemKey: res.Key})
	if errors.Is(err, pgx.ErrNoRows) {
		return model.IdempotencyRecord{}, notFound("idempotency reservation")
	}
	if err != nil {
		return model.IdempotencyRecord{}, fmt.Errorf("get idempotency key: %w", err)
	}
	rec := toIdempotencyRecord(&row)
	if !rec.SameReservation(*res) {
		return model.IdempotencyRecord{}, notFound("idempotency reservation")
	}
	return rec, nil
}

func checkReservation(orgID model.OrgID, res *model.IdempotencyRecord) error {
	if orgID == "" || res.OrgID != orgID {
		return model.Invalid("idempotency_key", "reservation must belong to the tenant")
	}
	return nil
}

// Complete implements ports.IdempotencyStore.
func (v *view) Complete(ctx context.Context, orgID model.OrgID, reservation model.IdempotencyRecord, resourceID string, response []byte, now time.Time, retention time.Duration) error {
	if retention <= 0 {
		return model.Invalid("retention", "must be positive")
	}
	if err := checkReservation(orgID, &reservation); err != nil {
		return err
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "complete idempotency key", orgID, true, func(q *storedb.Queries) error {
		n, err := q.CompleteIdempotencyKey(ctx, storedb.CompleteIdempotencyKeyParams{
			ResourceID: nullString(resourceID), Response: slices.Clone(response), ExpiresAt: now.Add(retention),
			OrgID: org, Operation: reservation.Operation, IdemKey: reservation.Key, RequestHash: reservation.RequestHash[:],
			CreatedAt: reservation.CreatedAt, CompletedAt: now,
		})
		if err != nil || n == 1 {
			return err
		}
		// Not completed: report why.
		rec, err := heldReservation(ctx, q, &reservation)
		if err != nil {
			return err
		}
		if rec.Expired(now) {
			return notFound("idempotency reservation")
		}
		return fmt.Errorf("postgres: idempotency key already completed: %w", model.ErrConflict)
	})
}

// Release implements ports.IdempotencyStore.
func (v *view) Release(ctx context.Context, orgID model.OrgID, reservation model.IdempotencyRecord) error {
	if err := checkReservation(orgID, &reservation); err != nil {
		return err
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "release idempotency key", orgID, true, func(q *storedb.Queries) error {
		n, err := q.ReleaseIdempotencyKey(ctx, storedb.ReleaseIdempotencyKeyParams{
			OrgID: org, Operation: reservation.Operation, IdemKey: reservation.Key,
			RequestHash: reservation.RequestHash[:], CreatedAt: reservation.CreatedAt,
		})
		if err != nil || n == 1 {
			return err
		}
		if _, err := heldReservation(ctx, q, &reservation); err != nil {
			return err
		}
		return fmt.Errorf("postgres: idempotency key already completed: %w", model.ErrConflict)
	})
}

func validActor(a model.ActorType) bool {
	switch a {
	case model.ActorCredential, model.ActorMCPToken, model.ActorUser, model.ActorSystem, model.ActorStaff:
		return true
	default:
		return false
	}
}

// AppendAudit implements ports.AuditStore. audit_logs has no foreign key
// (rows outlive the organization), so the organization is checked here.
func (v *view) AppendAudit(ctx context.Context, orgID model.OrgID, event model.AuditEvent) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if event.ID == "" || orgID == "" || event.OrgID != orgID {
		return model.Invalid("audit_event", "id is required and org_id must match the tenant")
	}
	if err := requireTime("occurred_at", event.OccurredAt); err != nil {
		return err
	}
	if !validActor(event.ActorType) {
		return model.Invalid("actor_type", "unknown actor type")
	}
	id, err := fromModel(event.ID.UUID())
	if err != nil {
		return err
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "append audit", orgID, true, func(q *storedb.Queries) error {
		if err := requireOrganization(ctx, q, org); err != nil {
			return err
		}
		return q.AppendAudit(ctx, storedb.AppendAuditParams{
			ID: id, OrgID: org, ActorType: string(event.ActorType), ActorID: event.ActorID, Action: event.Action,
			ToolName: event.ToolName, ArgsSha256: event.ArgsSHA256, ResultReason: event.ResultReason,
			DurationNs: int64(event.Duration), RequestID: event.RequestID, OccurredAt: event.OccurredAt,
		})
	})
}

// auditBounds is the time range of a filter: an unset bound admits every
// event.
func auditBounds(filter model.AuditFilter) (from, to time.Time) {
	from, to = filter.From, filter.To
	if from.IsZero() {
		from = firstPageAfter
	}
	if to.IsZero() {
		to = firstPageBefore
	}
	return from, to
}

// ListAudit implements ports.AuditStore.
func (v *view) ListAudit(ctx context.Context, orgID model.OrgID, filter model.AuditFilter, page model.PageRequest) (model.Page[model.AuditEvent], error) {
	if err := filter.Validate(); err != nil {
		return model.Page[model.AuditEvent]{}, err
	}
	org, err := orgParam(orgID)
	if err != nil {
		return model.Page[model.AuditEvent]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.AuditEvent]{}, err
	}
	from, to := auditBounds(filter)
	var rows []storedb.AuditLog
	err = v.tenantCall(ctx, "list audit", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListAudit(ctx, storedb.ListAuditParams{
			OrgID: org, ActorType: string(filter.ActorType), ActorID: filter.ActorID, Action: filter.Action,
			OccurredFrom: from, OccurredTo: to, BeforeOccurredAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.AuditEvent]{}, err
	}
	return auditPage(rows, page), nil
}

// ListPlatformAudit implements ports.AuditStore.
func (v *view) ListPlatformAudit(ctx context.Context, filter model.AuditFilter, page model.PageRequest) (model.Page[model.AuditEvent], error) {
	if err := filter.Validate(); err != nil {
		return model.Page[model.AuditEvent]{}, err
	}
	org, err := optionalUUID(filter.OrgID, parseOrg)
	if err != nil {
		return model.Page[model.AuditEvent]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.AuditEvent]{}, err
	}
	from, to := auditBounds(filter)
	var rows []storedb.AuditLog
	err = v.platformCall(ctx, "list platform audit", false, func(q *storedb.Queries) error {
		rows, err = q.ListPlatformAudit(ctx, storedb.ListPlatformAuditParams{
			OrgID: org, ActorType: string(filter.ActorType), ActorID: filter.ActorID, Action: filter.Action,
			OccurredFrom: from, OccurredTo: to, BeforeOccurredAt: start.at, BeforeID: start.id, RowLimit: int64(pageLimit(page)),
		})
		return err
	})
	if err != nil {
		return model.Page[model.AuditEvent]{}, err
	}
	return auditPage(rows, page), nil
}

func auditPage(rows []storedb.AuditLog, page model.PageRequest) model.Page[model.AuditEvent] {
	return finishPage(rows, page,
		func(r storedb.AuditLog) cursor { return cursor{r.OccurredAt, r.ID} },
		func(r storedb.AuditLog) model.AuditEvent {
			return model.AuditEvent{
				ID: model.NewAuditEventID(model.UUID(r.ID)), OrgID: toOrgID(r.OrgID), ActorType: model.ActorType(r.ActorType),
				ActorID: r.ActorID, Action: r.Action, ToolName: r.ToolName, ArgsSHA256: r.ArgsSha256,
				ResultReason: r.ResultReason, Duration: time.Duration(r.DurationNs), RequestID: r.RequestID,
				OccurredAt: utc(r.OccurredAt),
			}
		})
}

// natsSubject is the queue subject of a stream (PLAN.md §4).
func natsSubject(s model.Stream, org model.OrgID) string {
	if s == model.StreamMarketing {
		return "mkt.batch." + string(org)
	}
	return "tx.instant." + string(org)
}

// Enqueue implements ports.OutboxStore. The composite foreign key to
// messages (org_id, id) reports a message missing from the tenant as not
// found.
func (v *view) Enqueue(ctx context.Context, orgID model.OrgID, entry model.OutboxEntry) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if entry.MessageID == "" || orgID == "" || entry.OrgID != orgID {
		return model.Invalid("outbox_entry", "message_id is required and org_id must match the tenant")
	}
	if !entry.Stream.Valid() {
		return model.Invalid("stream", "unknown stream")
	}
	if err := requireTime("created_at", entry.CreatedAt); err != nil {
		return err
	}
	msg, err := fromModel(entry.MessageID.UUID())
	if err != nil {
		return err
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "enqueue outbox", orgID, true, func(q *storedb.Queries) error {
		return q.EnqueueOutbox(ctx, storedb.EnqueueOutboxParams{
			MessageID: msg, OrgID: org, Stream: string(entry.Stream), NatsSubject: natsSubject(entry.Stream, orgID),
			NatsMsgID: string(entry.MessageID), CreatedAt: entry.CreatedAt,
		})
	})
}

// maxClaim bounds one Claim.
const maxClaim = 10000

// Claim implements ports.OutboxStore through the SECURITY DEFINER
// concord_claim_outbox (FOR UPDATE SKIP LOCKED: concurrent relays never
// claim the same entry).
func (v *view) Claim(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]model.OutboxEntry, error) {
	if lease <= 0 || limit <= 0 {
		return nil, model.Invalid("claim", "lease and limit must be positive")
	}
	if err := requireTime("now", now); err != nil {
		return nil, err
	}
	var rows []storedb.ClaimOutboxRow
	err := v.platformCall(ctx, "claim outbox", true, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ClaimOutbox(ctx, storedb.ClaimOutboxParams{
			ClaimedAt: now, LeaseUntil: now.Add(lease), RowLimit: int64(min(limit, maxClaim)),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.OutboxEntry, len(rows))
	for i := range rows {
		r := &rows[i]
		out[i] = model.OutboxEntry{
			OrgID: toOrgID(r.OrgID), MessageID: model.NewMessageID(model.UUID(r.MessageID)), Stream: model.Stream(r.Stream),
			CreatedAt: utc(r.CreatedAt), Attempts: int(r.Attempts), LeaseUntil: optionalTime(r.LeaseUntil),
		}
	}
	return out, nil
}

// Ack implements ports.OutboxStore.
func (v *view) Ack(ctx context.Context, orgID model.OrgID, messageID model.MessageID) error {
	org, msg, err := messageKey(orgID, messageID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "ack outbox", orgID, true, func(q *storedb.Queries) error {
		n, err := q.AckOutbox(ctx, storedb.AckOutboxParams{OrgID: org, MessageID: msg})
		if err == nil && n == 0 {
			return notFound("outbox entry")
		}
		return err
	})
}
