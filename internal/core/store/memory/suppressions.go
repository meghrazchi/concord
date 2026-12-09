package memory

import (
	"context"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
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
	return s.insertSuppression(sup)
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
	if sup, ok := s.lookupSuppression(orgID, email, stream); ok {
		return sup, nil
	}
	return model.Suppression{}, notFound("suppression")
}

// lookupSuppression must be called with s.mu held.
func (s *view) lookupSuppression(orgID model.OrgID, email string, stream model.Stream) (model.Suppression, bool) {
	candidates := []supKey{
		{org: orgID, email: fold(email), stream: stream},
		{org: orgID, email: fold(email), stream: model.StreamAll},
	}
	if stream == model.StreamAll {
		candidates = append(candidates,
			supKey{org: orgID, email: fold(email), stream: model.StreamTransactional},
			supKey{org: orgID, email: fold(email), stream: model.StreamMarketing})
	}
	candidates = append(candidates, supKey{org: "", email: fold(email), stream: model.StreamAll})
	for _, k := range candidates {
		if id, ok := s.supIndex[k]; ok {
			return s.suppressions[id], true
		}
	}
	return model.Suppression{}, false
}

// FindSuppressions implements ports.SuppressionStore.
func (s *view) FindSuppressions(ctx context.Context, orgID model.OrgID, emails []string, stream model.Stream) (map[string]model.Suppression, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if err := s.scope(orgID); err != nil {
		return nil, err
	}
	if len(emails) > ports.MaxSuppressionLookup {
		return nil, model.Invalid("emails", "too many addresses")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]model.Suppression)
	for _, email := range emails {
		if sup, ok := s.lookupSuppression(orgID, email, stream); ok {
			out[email] = sup
		}
	}
	return out, nil
}

// AddGlobalSuppression implements ports.SuppressionStore.
func (s *view) AddGlobalSuppression(ctx context.Context, sup model.Suppression) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if s.tenant != "" {
		return notFound("organization")
	}
	if sup.ID == "" || sup.Email == "" || sup.OrgID != "" || sup.Stream != model.StreamAll {
		return model.Invalid("suppression", "id and email are required; platform-wide entries have no org_id and cover every stream")
	}
	if !sup.Reason.Valid() {
		return model.Invalid("reason", "unknown suppression reason")
	}
	if err := requireTime("created_at", sup.CreatedAt); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.insertSuppression(sup)
}

// insertSuppression must be called with s.mu held.
func (s *view) insertSuppression(sup model.Suppression) error {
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

// RemoveGlobalSuppression implements ports.SuppressionStore.
func (s *view) RemoveGlobalSuppression(ctx context.Context, email string) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if s.tenant != "" {
		return notFound("organization")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteSuppression(supKey{org: "", email: fold(email), stream: model.StreamAll})
}

// deleteSuppression must be called with s.mu held.
func (s *view) deleteSuppression(k supKey) error {
	id, ok := s.supIndex[k]
	if !ok {
		return notFound("suppression")
	}
	delete(s.supIndex, k)
	delete(s.suppressions, id)
	return nil
}

// RemoveSuppression implements ports.SuppressionStore.
func (s *view) RemoveSuppression(ctx context.Context, orgID model.OrgID, email string, stream model.Stream) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if orgID == "" {
		return notFound("suppression") // platform-wide entries have their own method
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteSuppression(supKey{org: orgID, email: fold(email), stream: stream})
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
		if orgID != "" && sup.OrgID == orgID && (filter.Reason == "" || sup.Reason == filter.Reason) {
			items = append(items, sup)
		}
	}
	s.mu.RUnlock()
	return paginate(items, func(x model.Suppression) sortKey { return sortKey{x.CreatedAt, string(x.ID)} }, true, page)
}
