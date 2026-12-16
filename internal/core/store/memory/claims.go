package memory

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

var _ ports.DomainDisputeStore = (*view)(nil)

// claimTables holds domain_claims and domain_disputes.
type claimTables struct {
	claims   map[model.DomainID]model.DomainClaim
	disputes map[model.DisputeID]model.DomainDispute
}

func newClaimTables() claimTables {
	return claimTables{claims: map[model.DomainID]model.DomainClaim{}, disputes: map[model.DisputeID]model.DomainDispute{}}
}

func (t claimTables) clone() claimTables {
	return claimTables{claims: maps.Clone(t.claims), disputes: maps.Clone(t.disputes)}
}

// removeOrganization deletes the organization's rows, like ON DELETE CASCADE.
func (t claimTables) removeOrganization(id model.OrgID) {
	deleteWhere(t.claims, func(_ model.DomainID, c model.DomainClaim) bool { return c.OrgID == id })
	deleteWhere(t.disputes, func(_ model.DisputeID, d model.DomainDispute) bool { return d.OrgID == id })
}

// SetOwnershipMissingSince implements ports.DomainStore.
func (s *view) SetOwnershipMissingSince(ctx context.Context, orgID model.OrgID, id model.DomainID, since time.Time) (model.Domain, error) {
	return s.updateDomain(ctx, orgID, id, func(d *model.Domain) { d.OwnershipMissingSince = since })
}

// PauseDomain implements ports.DomainStore.
func (s *view) PauseDomain(ctx context.Context, orgID model.OrgID, id model.DomainID, reason string) (model.Domain, error) {
	if reason == "" || len(reason) > 32 {
		return model.Domain{}, model.Invalid("reason", "is required and at most 32 bytes")
	}
	return s.updateDomain(ctx, orgID, id, func(d *model.Domain) {
		d.Status, d.PausedReason = model.DomainPaused, reason
	})
}

// ListUnverifiedDomains implements ports.DomainStore.
func (s *view) ListUnverifiedDomains(ctx context.Context, cutoff time.Time, limit int) ([]model.DomainRef, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if err := requireTime("cutoff", cutoff); err != nil || limit <= 0 {
		return nil, model.Invalid("cutoff", "a cutoff and a positive limit are required")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var due []model.Domain
	for id := range s.domains {
		d := s.domains[id]
		if d.VerifiedAt.IsZero() && d.Status != model.DomainSuspended && d.CreatedAt.Before(cutoff) && s.scope(d.OrgID) == nil {
			due = append(due, d)
		}
	}
	slices.SortFunc(due, func(a, b model.Domain) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	out := make([]model.DomainRef, 0, min(limit, len(due)))
	for i := 0; i < len(due) && i < limit; i++ {
		out = append(out, model.DomainRef{OrgID: due[i].OrgID, DomainID: due[i].ID})
	}
	return out, nil
}

// CreateDomainClaim implements ports.DomainStore.
func (s *view) CreateDomainClaim(ctx context.Context, orgID model.OrgID, claim model.DomainClaim) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if !sameTenant(orgID, claim.OrgID) {
		return model.Invalid("claim", "org_id must match the tenant")
	}
	if err := claim.Validate(); err != nil {
		return err //nolint:wrapcheck // names the field
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return err
	}
	for _, other := range s.claims.claims {
		if other.ID == claim.ID || (other.OrgID == orgID && strings.EqualFold(other.Name, claim.Name)) {
			return conflict("domain claim")
		}
	}
	s.claims.claims[claim.ID] = claim
	return nil
}

// GetDomainClaim implements ports.DomainStore.
func (s *view) GetDomainClaim(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.DomainClaim, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.DomainClaim{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	claim, ok := s.claims.claims[id]
	if !ok || claim.OrgID != orgID {
		return model.DomainClaim{}, notFound("domain claim")
	}
	return claim, nil
}

// GetDomainClaimByName implements ports.DomainStore.
func (s *view) GetDomainClaimByName(ctx context.Context, orgID model.OrgID, name string) (model.DomainClaim, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.DomainClaim{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, claim := range s.claims.claims {
		if claim.OrgID == orgID && strings.EqualFold(claim.Name, name) {
			return claim, nil
		}
	}
	return model.DomainClaim{}, notFound("domain claim")
}

// DeleteDomainClaim implements ports.DomainStore.
func (s *view) DeleteDomainClaim(ctx context.Context, orgID model.OrgID, id model.DomainID) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if claim, ok := s.claims.claims[id]; !ok || claim.OrgID != orgID {
		return notFound("domain claim")
	}
	delete(s.claims.claims, id)
	return nil
}

// ExpireDomainClaims implements ports.DomainStore.
func (s *view) ExpireDomainClaims(ctx context.Context, now time.Time, limit int) (int, error) {
	if err := s.live(ctx); err != nil {
		return 0, err
	}
	if err := requireTime("now", now); err != nil || limit <= 0 {
		return 0, model.Invalid("now", "a time and a positive limit are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []model.DomainClaim
	for _, claim := range s.claims.claims {
		if !claim.ExpiresAt.After(now) && s.scope(claim.OrgID) == nil {
			due = append(due, claim)
		}
	}
	slices.SortFunc(due, func(a, b model.DomainClaim) int {
		return cmp.Or(a.ExpiresAt.Compare(b.ExpiresAt), cmp.Compare(a.ID, b.ID))
	})
	n := min(limit, len(due))
	for _, claim := range due[:n] {
		delete(s.claims.claims, claim.ID)
	}
	return n, nil
}

// CreateDomainDispute implements ports.DomainDisputeStore.
func (s *view) CreateDomainDispute(ctx context.Context, orgID model.OrgID, dispute model.DomainDispute) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if !sameTenant(orgID, dispute.OrgID) {
		return model.Invalid("dispute", "org_id must match the tenant")
	}
	if err := dispute.Validate(); err != nil {
		return err //nolint:wrapcheck // names the field
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return err
	}
	for id := range s.claims.disputes {
		other := s.claims.disputes[id]
		if other.ID == dispute.ID || (other.OrgID == orgID && other.Status == model.DisputeOpen && strings.EqualFold(other.Name, dispute.Name)) {
			return conflict("domain dispute")
		}
	}
	dispute.Status = model.DisputeOpen
	s.claims.disputes[dispute.ID] = dispute
	return nil
}

// GetOpenDomainDisputeByName implements ports.DomainDisputeStore.
func (s *view) GetOpenDomainDisputeByName(ctx context.Context, orgID model.OrgID, name string) (model.DomainDispute, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.DomainDispute{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for id := range s.claims.disputes {
		dispute := s.claims.disputes[id]
		if dispute.OrgID == orgID && dispute.Status == model.DisputeOpen && strings.EqualFold(dispute.Name, name) {
			return dispute, nil
		}
	}
	return model.DomainDispute{}, notFound("domain dispute")
}

// CountOpenDomainDisputes implements ports.DomainDisputeStore.
func (s *view) CountOpenDomainDisputes(ctx context.Context, orgID model.OrgID) (int, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return 0, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for id := range s.claims.disputes {
		if dispute := s.claims.disputes[id]; dispute.OrgID == orgID && dispute.Status == model.DisputeOpen {
			n++
		}
	}
	return n, nil
}

// ResolveDomainDispute implements ports.DomainDisputeStore.
func (s *view) ResolveDomainDispute(ctx context.Context, orgID model.OrgID, id model.DisputeID, resolution model.DisputeResolution) (model.DomainDispute, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.DomainDispute{}, err
	}
	if err := resolution.Validate(); err != nil {
		return model.DomainDispute{}, err //nolint:wrapcheck // names the field
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	dispute, ok := s.claims.disputes[id]
	if !ok || dispute.OrgID != orgID || dispute.Status != model.DisputeOpen {
		return model.DomainDispute{}, notFound("open domain dispute")
	}
	dispute.Status = resolution.Decision.Status()
	dispute.ResolvedAt, dispute.ResolvedBy = resolution.ResolvedAt, resolution.ResolvedBy
	dispute.Reason, dispute.Ticket = resolution.Reason, resolution.Ticket
	s.claims.disputes[id] = dispute
	return dispute, nil
}

// GetDomainDispute implements ports.DomainDisputeStore.
func (s *view) GetDomainDispute(ctx context.Context, id model.DisputeID) (model.DomainDispute, error) {
	if err := s.live(ctx); err != nil {
		return model.DomainDispute{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	dispute, ok := s.claims.disputes[id]
	if !ok || s.scope(dispute.OrgID) != nil {
		return model.DomainDispute{}, notFound("domain dispute")
	}
	return dispute, nil
}

// ListDomainDisputes implements ports.DomainDisputeStore.
func (s *view) ListDomainDisputes(ctx context.Context, query model.DomainDisputeQuery) ([]model.DomainDispute, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if err := query.Validate(); err != nil {
		return nil, err //nolint:wrapcheck // names the field
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var rows []model.DomainDispute
	for id := range s.claims.disputes {
		dispute := s.claims.disputes[id]
		if s.scope(dispute.OrgID) != nil || (query.Status != "" && dispute.Status != query.Status) {
			continue
		}
		if query.After != "" && cmp.Or(dispute.CreatedAt.Compare(query.AfterCreatedAt), cmp.Compare(dispute.ID, query.After)) <= 0 {
			continue
		}
		rows = append(rows, dispute)
	}
	slices.SortFunc(rows, func(a, b model.DomainDispute) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return slices.Clone(rows[:min(query.Limit, len(rows))]), nil
}
