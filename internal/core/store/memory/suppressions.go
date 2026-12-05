package memory

import (
	"context"

	"github.com/meghrazchi/concord/internal/core/model"
)

// AddSuppression implements ports.SuppressionStore.
func (s *view) AddSuppression(ctx context.Context, orgID model.OrgID, sup model.Suppression) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if sup.ID == "" || sup.Email == "" || !sameTenant(orgID, sup.OrgID) {
		return model.Invalid("suppression", "id and email are required and org_id must match the tenant")
	}
	if sup.Stream != model.StreamAll && !sup.Stream.Valid() {
		return model.Invalid("stream", "unknown stream")
	}
	if !sup.Reason.Valid() {
		return model.Invalid("reason", "unknown suppression reason")
	}
	if err := requireTime("created_at", sup.CreatedAt); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(sup.OrgID); err != nil {
		return err
	}
	if _, dup := s.suppressions[sup.ID]; dup {
		return conflict("suppression id")
	}
	k := supKey{org: sup.OrgID, email: fold(sup.Email), stream: sup.Stream}
	if _, dup := s.supIndex[k]; dup {
		return conflict("suppression entry")
	}
	s.suppressions[sup.ID] = sup
	s.supIndex[k] = sup.ID
	return nil
}

// FindSuppression implements ports.SuppressionStore.
func (s *view) FindSuppression(ctx context.Context, orgID model.OrgID, email string, stream model.Stream) (model.Suppression, error) {
	if err := s.live(ctx); err != nil {
		return model.Suppression{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Suppression{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	candidates := []model.Stream{stream, model.StreamAll}
	if stream == model.StreamAll {
		candidates = []model.Stream{model.StreamAll, model.StreamTransactional, model.StreamMarketing}
	}
	for _, st := range candidates {
		if id, ok := s.supIndex[supKey{org: orgID, email: fold(email), stream: st}]; ok {
			return s.suppressions[id], nil
		}
	}
	return model.Suppression{}, notFound("suppression")
}

// RemoveSuppression implements ports.SuppressionStore.
func (s *view) RemoveSuppression(ctx context.Context, orgID model.OrgID, email string, stream model.Stream) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := supKey{org: orgID, email: fold(email), stream: stream}
	id, ok := s.supIndex[k]
	if !ok {
		return notFound("suppression")
	}
	delete(s.supIndex, k)
	delete(s.suppressions, id)
	return nil
}

// ListSuppressions implements ports.SuppressionStore.
func (s *view) ListSuppressions(ctx context.Context, orgID model.OrgID, filter model.SuppressionFilter, page model.PageRequest) (model.Page[model.Suppression], error) {
	if err := s.live(ctx); err != nil {
		return model.Page[model.Suppression]{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Page[model.Suppression]{}, err
	}
	s.mu.RLock()
	items := make([]model.Suppression, 0)
	for _, sup := range s.suppressions {
		if sup.OrgID == orgID && (filter.Reason == "" || sup.Reason == filter.Reason) {
			items = append(items, sup)
		}
	}
	s.mu.RUnlock()
	return paginate(items, func(x model.Suppression) sortKey { return sortKey{x.CreatedAt, string(x.ID)} }, true, page)
}
