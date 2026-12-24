package memory

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Reserve implements ports.IdempotencyStore.
func (s *view) Reserve(ctx context.Context, orgID model.OrgID, operation, key string, hash model.RequestHash, now time.Time, lease time.Duration) (model.IdempotencyRecord, bool, error) {
	if err := s.live(ctx); err != nil {
		return model.IdempotencyRecord{}, false, err
	}
	if err := s.scope(orgID); err != nil {
		return model.IdempotencyRecord{}, false, err
	}
	if operation == "" || key == "" || lease <= 0 {
		return model.IdempotencyRecord{}, false, model.Invalid("idempotency_key", "operation, key and a positive lease are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := idemKey{org: orgID, operation: operation, key: key}
	if rec, ok := s.idem[k]; ok && !rec.Expired(now) {
		if rec.RequestHash != hash {
			return model.IdempotencyRecord{}, false, model.ErrIdempotencyConflict
		}
		rec.Response = slices.Clone(rec.Response)
		return rec, false, nil
	}
	rec := model.IdempotencyRecord{
		OrgID: orgID, Operation: operation, Key: key, RequestHash: hash,
		State: model.IdempotencyInProgress, CreatedAt: now, ExpiresAt: now.Add(lease),
	}
	s.idem[k] = rec
	return rec, true, nil
}

// heldReservation returns the stored record of reservation if that exact
// reservation still holds its key (completed or not, expired or not). It must
// be called with s.mu held.
func (s *view) heldReservation(orgID model.OrgID, reservation model.IdempotencyRecord) (idemKey, model.IdempotencyRecord, error) {
	if orgID == "" || reservation.OrgID != orgID {
		return idemKey{}, model.IdempotencyRecord{}, model.Invalid("idempotency_key", "reservation must belong to the tenant")
	}
	k := idemKey{org: orgID, operation: reservation.Operation, key: reservation.Key}
	rec, ok := s.idem[k]
	if !ok || !rec.SameReservation(reservation) {
		return idemKey{}, model.IdempotencyRecord{}, notFound("idempotency reservation")
	}
	return k, rec, nil
}

// Complete implements ports.IdempotencyStore.
func (s *view) Complete(ctx context.Context, orgID model.OrgID, reservation model.IdempotencyRecord, resourceID string, response []byte, now time.Time, retention time.Duration) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if retention <= 0 {
		return model.Invalid("retention", "must be positive")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k, rec, err := s.heldReservation(orgID, reservation)
	if err != nil {
		return err
	}
	if rec.Expired(now) {
		return notFound("idempotency reservation")
	}
	if rec.State == model.IdempotencyCompleted {
		return conflict("idempotency key already completed")
	}
	rec.State = model.IdempotencyCompleted
	rec.ResourceID = resourceID
	rec.Response = slices.Clone(response)
	rec.ExpiresAt = now.Add(retention)
	s.idem[k] = rec
	return nil
}

// Release implements ports.IdempotencyStore.
func (s *view) Release(ctx context.Context, orgID model.OrgID, reservation model.IdempotencyRecord) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k, rec, err := s.heldReservation(orgID, reservation)
	if err != nil {
		return err
	}
	if rec.State == model.IdempotencyCompleted {
		return conflict("idempotency key already completed")
	}
	delete(s.idem, k)
	return nil
}

// AppendAudit implements ports.AuditStore.
func (s *view) AppendAudit(ctx context.Context, orgID model.OrgID, event model.AuditEvent) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if event.ID == "" || !sameTenant(orgID, event.OrgID) {
		return model.Invalid("audit_event", "id is required and org_id must match the tenant")
	}
	if err := requireTime("occurred_at", event.OccurredAt); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(event.OrgID); err != nil {
		return err
	}
	if _, dup := s.audit[event.ID]; dup {
		return conflict("audit event id")
	}
	s.audit[event.ID] = event
	s.auditBy[event.OrgID] = append(s.auditBy[event.OrgID], event.ID)
	return nil
}

// ListAudit implements ports.AuditStore.
func (s *view) ListAudit(ctx context.Context, orgID model.OrgID, filter model.AuditFilter, page model.PageRequest) (model.Page[model.AuditEvent], error) {
	if err := filter.Validate(); err != nil {
		return model.Page[model.AuditEvent]{}, fmt.Errorf("memory: %w", err)
	}
	filter.OrgID = ""
	if err := s.live(ctx); err != nil {
		return model.Page[model.AuditEvent]{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Page[model.AuditEvent]{}, err
	}
	s.mu.RLock()
	ids := s.auditBy[orgID]
	items := make([]model.AuditEvent, 0, len(ids))
	for _, id := range ids {
		if event := s.audit[id]; filter.Matches(event) {
			items = append(items, event)
		}
	}
	s.mu.RUnlock()
	return paginate(items, func(e model.AuditEvent) sortKey { return sortKey{e.OccurredAt, string(e.ID)} }, true, page)
}

// ListPlatformAudit implements ports.AuditStore.
func (s *view) ListPlatformAudit(ctx context.Context, filter model.AuditFilter, page model.PageRequest) (model.Page[model.AuditEvent], error) {
	if err := filter.Validate(); err != nil {
		return model.Page[model.AuditEvent]{}, fmt.Errorf("memory: %w", err)
	}
	if err := s.live(ctx); err != nil {
		return model.Page[model.AuditEvent]{}, err
	}
	s.mu.RLock()
	items := make([]model.AuditEvent, 0, len(s.audit))
	for id := range s.audit {
		if event := s.audit[id]; s.scope(event.OrgID) == nil && filter.Matches(event) {
			items = append(items, event)
		}
	}
	s.mu.RUnlock()
	return paginate(items, func(e model.AuditEvent) sortKey { return sortKey{e.OccurredAt, string(e.ID)} }, true, page)
}
