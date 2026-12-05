package memory

import (
	"context"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// CreateDomain implements ports.DomainStore.
func (s *view) CreateDomain(ctx context.Context, orgID model.OrgID, d model.Domain) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if d.ID == "" || d.Name == "" || !sameTenant(orgID, d.OrgID) {
		return model.Invalid("domain", "id and name are required and org_id must match the tenant")
	}
	if err := requireTime("created_at", d.CreatedAt); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(d.OrgID); err != nil {
		return err
	}
	if _, dup := s.domains[d.ID]; dup {
		return conflict("domain id")
	}
	if _, dup := s.domainNames[fold(d.Name)]; dup {
		return conflict("domain name")
	}
	s.domains[d.ID] = d
	s.domainNames[fold(d.Name)] = d.ID
	return nil
}

// domain must be called with s.mu held.
func (s *view) domain(orgID model.OrgID, id model.DomainID) (model.Domain, error) {
	d, ok := s.domains[id]
	if !ok || d.OrgID != orgID {
		return model.Domain{}, notFound("domain")
	}
	return d, nil
}

// GetDomain implements ports.DomainStore.
func (s *view) GetDomain(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.Domain, error) {
	if err := s.live(ctx); err != nil {
		return model.Domain{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Domain{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.domain(orgID, id)
}

// GetDomainByName implements ports.DomainStore.
func (s *view) GetDomainByName(ctx context.Context, orgID model.OrgID, name string) (model.Domain, error) {
	if err := s.live(ctx); err != nil {
		return model.Domain{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Domain{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.domainNames[fold(name)]
	if !ok {
		return model.Domain{}, notFound("domain")
	}
	return s.domain(orgID, id)
}

// ListDomains implements ports.DomainStore.
func (s *view) ListDomains(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Domain], error) {
	if err := s.live(ctx); err != nil {
		return model.Page[model.Domain]{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Page[model.Domain]{}, err
	}
	s.mu.RLock()
	items := make([]model.Domain, 0)
	for id := range s.domains {
		if s.domains[id].OrgID == orgID {
			items = append(items, s.domains[id])
		}
	}
	s.mu.RUnlock()
	return paginate(items, func(d model.Domain) sortKey { return sortKey{d.CreatedAt, string(d.ID)} }, true, page)
}

// UpdateDomainStatus implements ports.DomainStore.
func (s *view) UpdateDomainStatus(ctx context.Context, orgID model.OrgID, id model.DomainID, status model.DomainStatus, at time.Time) (model.Domain, error) {
	if err := s.live(ctx); err != nil {
		return model.Domain{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Domain{}, err
	}
	if !status.Valid() {
		return model.Domain{}, model.Invalid("status", "unknown domain status")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.domain(orgID, id)
	if err != nil {
		return model.Domain{}, err
	}
	d.Status = status
	if status == model.DomainActive && d.VerifiedAt.IsZero() {
		d.VerifiedAt = at
	}
	s.domains[id] = d
	return d, nil
}

func cloneChecks(in []model.DNSCheck) []model.DNSCheck {
	out := slices.Clone(in)
	for i := range out {
		out[i].Observed = slices.Clone(out[i].Observed)
	}
	return out
}

// PutDNSChecks implements ports.DomainStore.
func (s *view) PutDNSChecks(ctx context.Context, orgID model.OrgID, id model.DomainID, checks []model.DNSCheck) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.domain(orgID, id); err != nil {
		return err
	}
	s.dnsChecks[id] = cloneChecks(checks)
	return nil
}

// ListDNSChecks implements ports.DomainStore.
func (s *view) ListDNSChecks(ctx context.Context, orgID model.OrgID, id model.DomainID) ([]model.DNSCheck, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if err := s.scope(orgID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, err := s.domain(orgID, id); err != nil {
		return nil, err
	}
	return cloneChecks(s.dnsChecks[id]), nil
}
