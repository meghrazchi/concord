package memory

import (
	"context"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Enqueue implements ports.OutboxStore.
func (s *view) Enqueue(ctx context.Context, orgID model.OrgID, entry model.OutboxEntry) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if entry.MessageID == "" || !sameTenant(orgID, entry.OrgID) {
		return model.Invalid("outbox_entry", "message_id is required and org_id must match the tenant")
	}
	if !entry.Stream.Valid() {
		return model.Invalid("stream", "unknown stream")
	}
	if err := requireTime("created_at", entry.CreatedAt); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.message(orgID, entry.MessageID); err != nil {
		return err
	}
	if _, dup := s.outbox[entry.MessageID]; dup {
		return conflict("outbox entry")
	}
	s.outbox[entry.MessageID] = entry
	return nil
}

// Claim implements ports.OutboxStore.
func (s *view) Claim(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]model.OutboxEntry, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if lease <= 0 || limit <= 0 {
		return nil, model.Invalid("claim", "lease and limit must be positive")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	free := make([]model.OutboxEntry, 0)
	for id := range s.outbox {
		e := s.outbox[id]
		if !now.Before(e.LeaseUntil) && s.scope(e.OrgID) == nil {
			free = append(free, e)
		}
	}
	slices.SortFunc(free, func(a, b model.OutboxEntry) int {
		return compareKeys(sortKey{a.CreatedAt, string(a.MessageID)}, sortKey{b.CreatedAt, string(b.MessageID)})
	})
	claimed := free[:min(limit, len(free))]
	for i := range claimed {
		claimed[i].Attempts++
		claimed[i].LeaseUntil = now.Add(lease)
		s.outbox[claimed[i].MessageID] = claimed[i]
	}
	return slices.Clone(claimed), nil
}

// Ack implements ports.OutboxStore.
func (s *view) Ack(ctx context.Context, orgID model.OrgID, messageID model.MessageID) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.outbox[messageID]
	if !ok || e.OrgID != orgID {
		return notFound("outbox entry")
	}
	delete(s.outbox, messageID)
	return nil
}
