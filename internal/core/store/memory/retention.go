package memory

import (
	"context"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// SetTxBodyPurgeDays sets the transactional body retention of an
// organization (organizations.tx_body_purge_days; there is no port for it
// yet). Errors: ErrNotFound when the organization does not exist;
// ErrInvalid for days outside 0 to model.MaxBodyRetentionDays.
func (s *view) SetTxBodyPurgeDays(ctx context.Context, orgID model.OrgID, days int) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if !model.ValidTxBodyPurgeDays(days) {
		return model.Invalid("tx_body_purge_days", "must be between 0 and 90")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return err
	}
	s.txBodyPurgeDays[orgID] = days
	return nil
}

// txDays returns an organization's transactional body retention. It must be
// called with s.mu held.
func (s *view) txDays(orgID model.OrgID) int {
	if d, ok := s.txBodyPurgeDays[orgID]; ok {
		return d
	}
	return model.DefaultTxBodyPurgeDays
}

// ListPurgeableBodies implements ports.RetentionStore.
func (s *view) ListPurgeableBodies(ctx context.Context, now time.Time, limit int) ([]model.PurgeCandidate, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, model.Invalid("limit", "must be positive")
	}
	if err := requireTime("now", now); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var due []model.Message
	for id := range s.messages {
		m := s.messages[id]
		if m.BlobKey == "" || (s.tenant != "" && m.OrgID != s.tenant) {
			continue
		}
		if model.BodyPurgeDue(m.Stream, m.CreatedAt, now, s.txDays(m.OrgID), hasPending(&m)) {
			due = append(due, m)
		}
	}
	slices.SortFunc(due, func(a, b model.Message) int {
		return compareKeys(sortKey{a.CreatedAt, string(a.ID)}, sortKey{b.CreatedAt, string(b.ID)})
	})
	due = due[:min(len(due), limit, ports.MaxPurgeBatch)]
	out := make([]model.PurgeCandidate, len(due))
	for i := range due {
		out[i] = model.PurgeCandidate{OrgID: due[i].OrgID, MessageID: due[i].ID, Stream: due[i].Stream, BlobKey: due[i].BlobKey}
	}
	return out, nil
}

// hasPending reports whether a recipient of m is still waiting for
// delivery.
func hasPending(m *model.Message) bool {
	return slices.ContainsFunc(m.Recipients, func(r model.Recipient) bool { return r.Status.Pending() })
}

// MarkBodyPurged implements ports.RetentionStore.
func (s *view) MarkBodyPurged(ctx context.Context, orgID model.OrgID, id model.MessageID, blobKey string, now time.Time) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if blobKey == "" {
		return model.Invalid("blob_key", "is required")
	}
	if err := requireTime("now", now); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.message(orgID, id)
	if err != nil {
		return err
	}
	if m.BlobKey != blobKey {
		return nil // already purged, or pointing at other content
	}
	m.BlobKey, m.BodyPurgedAt = "", now
	s.messages[id] = m
	return nil
}
