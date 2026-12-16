package memory

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// CreateDomain implements ports.DomainStore.
func (s *view) CreateDomain(ctx context.Context, orgID model.OrgID, domain model.Domain) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if domain.ID == "" || domain.Name == "" || !sameTenant(orgID, domain.OrgID) {
		return model.Invalid("domain", "id and name are required and org_id must match the tenant")
	}
	if err := requireTime("created_at", domain.CreatedAt); err != nil {
		return err
	}
	domain.DKIMMode = domain.DKIMMode.Effective()
	if !domain.DKIMMode.Valid() {
		return model.Invalid("dkim_mode", "unknown DKIM mode")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(domain.OrgID); err != nil {
		return err
	}
	if _, dup := s.domains[domain.ID]; dup {
		return conflict("domain id")
	}
	if _, dup := s.domainNames[fold(domain.Name)]; dup {
		return conflict("domain name")
	}
	s.domains[domain.ID] = domain
	s.domainNames[fold(domain.Name)] = domain.ID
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

// LockDomain implements ports.DomainStore. Memory transactions run one at
// a time, so the read inside one is already the latest state and nothing
// can change the domain before the transaction ends.
func (s *view) LockDomain(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.Domain, error) {
	return s.GetDomain(ctx, orgID, id)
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

// LookupDomainByName implements ports.DomainStore.
func (s *view) LookupDomainByName(ctx context.Context, name string) (model.Domain, error) {
	if err := s.live(ctx); err != nil {
		return model.Domain{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.domainNames[fold(name)]
	if !ok {
		return model.Domain{}, notFound("domain")
	}
	d := s.domains[id]
	if s.scope(d.OrgID) != nil {
		return model.Domain{}, notFound("domain")
	}
	return d, nil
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
func (s *view) UpdateDomainStatus(ctx context.Context, orgID model.OrgID, id model.DomainID, status model.DomainStatus, changedAt time.Time) (model.Domain, error) {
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
	d.PausedReason = ""
	if status == model.DomainActive && d.VerifiedAt.IsZero() {
		d.VerifiedAt = changedAt
	}
	s.domains[id] = d
	return d, nil
}

// SetDKIMMode implements ports.DomainStore.
func (s *view) SetDKIMMode(ctx context.Context, orgID model.OrgID, id model.DomainID, mode model.DKIMMode) (model.Domain, error) {
	if err := s.live(ctx); err != nil {
		return model.Domain{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Domain{}, err
	}
	if !mode.Valid() {
		return model.Domain{}, model.Invalid("dkim_mode", "unknown DKIM mode")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.domain(orgID, id)
	if err != nil {
		return model.Domain{}, err
	}
	d.DKIMMode = mode
	s.domains[id] = d
	return d, nil
}

// SetTrackingEnabled implements ports.DomainStore.
func (s *view) SetTrackingEnabled(ctx context.Context, orgID model.OrgID, id model.DomainID, enabled bool) (model.Domain, error) {
	return s.updateDomain(ctx, orgID, id, func(d *model.Domain) { d.TrackingEnabled = enabled })
}

// SetBIMI implements ports.DomainStore.
func (s *view) SetBIMI(ctx context.Context, orgID model.OrgID, id model.DomainID, logoURL, certificateURL string) (model.Domain, error) {
	return s.updateDomain(ctx, orgID, id, func(d *model.Domain) {
		d.BIMILogoURL, d.BIMICertificateURL = logoURL, certificateURL
	})
}

// SetTrackingCertificateReady implements ports.DomainStore.
func (s *view) SetTrackingCertificateReady(ctx context.Context, orgID model.OrgID, id model.DomainID, ready bool) (model.Domain, error) {
	return s.updateDomain(ctx, orgID, id, func(d *model.Domain) { d.TrackingCertificateReady = ready })
}

// updateDomain applies change to one domain of the tenant.
func (s *view) updateDomain(ctx context.Context, orgID model.OrgID, id model.DomainID, change func(*model.Domain)) (model.Domain, error) {
	if err := s.live(ctx); err != nil {
		return model.Domain{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Domain{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.domain(orgID, id)
	if err != nil {
		return model.Domain{}, err
	}
	change(&d)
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

func cloneDKIMKeys(in []model.DKIMKey) []model.DKIMKey {
	out := slices.Clone(in)
	for i := range out {
		out[i].PublicKey = slices.Clone(out[i].PublicKey)
		out[i].PrivateKeySealed = slices.Clone(out[i].PrivateKeySealed)
	}
	return out
}

func validDKIMKey(orgID model.OrgID, k *model.DKIMKey) error {
	if !sameTenant(orgID, k.OrgID) {
		return model.Invalid("dkim_key", "org_id must match the tenant")
	}
	return model.CheckDKIMKey(orgID, k) //nolint:wrapcheck // a validation error is returned as is
}

// PutDKIMKey implements ports.DomainStore.
func (s *view) PutDKIMKey(ctx context.Context, orgID model.OrgID, k model.DKIMKey) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if err := validDKIMKey(orgID, &k); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.domain(orgID, k.DomainID); err != nil {
		return err
	}
	if k.Status == model.DKIMKeyPending && slices.ContainsFunc(s.dkimKeys[k.DomainID], func(o model.DKIMKey) bool {
		return o.Status == model.DKIMKeyPending && o.Algorithm == k.Algorithm && o.Selector != k.Selector
	}) {
		return conflict("pending dkim key")
	}
	k = cloneDKIMKeys([]model.DKIMKey{k})[0]
	keys := slices.DeleteFunc(slices.Clone(s.dkimKeys[k.DomainID]), func(o model.DKIMKey) bool {
		return o.Selector == k.Selector && o.Algorithm == k.Algorithm
	})
	keys = append(keys, k)
	slices.SortStableFunc(keys, func(a, b model.DKIMKey) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.Selector, b.Selector), cmp.Compare(a.Algorithm, b.Algorithm))
	})
	s.dkimKeys[k.DomainID] = keys
	return nil
}

// ListDKIMKeys implements ports.DomainStore.
func (s *view) ListDKIMKeys(ctx context.Context, orgID model.OrgID, id model.DomainID) ([]model.DKIMKey, error) {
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
	out := cloneDKIMKeys(s.dkimKeys[id])
	if out == nil {
		out = []model.DKIMKey{}
	}
	return out, nil
}

// ClaimDomainChecks implements ports.DomainStore.
func (s *view) ClaimDomainChecks(ctx context.Context, now time.Time, lease time.Duration, pendingSince time.Time, limit int) ([]model.Domain, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if lease <= 0 || limit <= 0 {
		return nil, model.Invalid("claim", "lease and limit must be positive")
	}
	if err := requireTime("now", now); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	due := make([]model.Domain, 0)
	for id := range s.domains {
		d := s.domains[id]
		if s.scope(d.OrgID) != nil || !d.Status.Reconciled() || d.NextCheckAt.After(now) {
			continue
		}
		if d.Status == model.DomainPending && d.CreatedAt.Before(pendingSince) {
			continue
		}
		due = append(due, d)
	}
	slices.SortFunc(due, func(a, b model.Domain) int {
		return cmp.Or(compareDue(a.NextCheckAt, b.NextCheckAt), cmp.Compare(a.ID, b.ID))
	})
	claimed := due[:min(limit, len(due))]
	for i := range claimed {
		claimed[i].NextCheckAt = now.Add(lease)
		s.domains[claimed[i].ID] = claimed[i]
	}
	return slices.Clone(claimed), nil
}

// compareDue orders due times with the zero time (never checked) first.
func compareDue(a, b time.Time) int {
	switch {
	case a.IsZero() && b.IsZero():
		return 0
	case a.IsZero():
		return -1
	case b.IsZero():
		return 1
	default:
		return a.Compare(b)
	}
}

// ScheduleDomainCheck implements ports.DomainStore.
func (s *view) ScheduleDomainCheck(ctx context.Context, orgID model.OrgID, id model.DomainID, sched model.DomainCheckSchedule) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if err := validSchedule(sched); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.domain(orgID, id)
	if err != nil {
		return err
	}
	if !d.NextCheckAt.Equal(sched.Claim) {
		return conflict("domain check claim")
	}
	d.LastCheckedAt, d.NextCheckAt, d.CheckFailures = sched.CheckedAt, sched.NextCheckAt, sched.Failures
	s.domains[id] = d
	return nil
}

func validSchedule(sched model.DomainCheckSchedule) error {
	for _, t := range []struct {
		field string
		at    time.Time
	}{{"claim", sched.Claim}, {"checked_at", sched.CheckedAt}, {"next_check_at", sched.NextCheckAt}} {
		if err := requireTime(t.field, t.at); err != nil {
			return err
		}
	}
	if sched.Failures < 0 {
		return model.Invalid("failures", "must not be negative")
	}
	return nil
}

// ListDKIMRotationDue implements ports.DomainStore.
func (s *view) ListDKIMRotationDue(ctx context.Context, query model.DKIMRotationQuery) ([]model.DKIMRotationRef, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if err := query.Validate(); err != nil {
		return nil, err //nolint:wrapcheck // a validation error is returned as is
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	due := make([]model.DKIMRotationRef, 0)
	for id := range s.domains {
		org, status := s.domains[id].OrgID, s.domains[id].Status
		if s.scope(org) != nil || (query.After != "" && id <= query.After) {
			continue
		}
		if rotationDue(status, s.dkimKeys[id], query) {
			due = append(due, model.DKIMRotationRef{OrgID: org, DomainID: id})
		}
	}
	slices.SortFunc(due, func(a, b model.DKIMRotationRef) int { return cmp.Compare(a.DomainID, b.DomainID) })
	return slices.Clone(due[:min(query.Limit, len(due))]), nil
}

// rotationDue reports whether domain d with keys has DKIM rotation work.
func rotationDue(status model.DomainStatus, keys []model.DKIMKey, query model.DKIMRotationQuery) bool {
	var newestActive time.Time
	pending := false
	for i := range keys {
		k := &keys[i]
		switch k.Status {
		case model.DKIMKeyPending:
			pending = true
		case model.DKIMKeyRetired:
			if !k.Erased() && !k.RetiredAt.IsZero() && !k.RetiredAt.After(query.RetiredBefore) {
				return true
			}
		case model.DKIMKeyActive:
			if t := k.ActiveSince(); t.After(newestActive) {
				newestActive = t
			}
		}
	}
	if pending {
		return true
	}
	return status == model.DomainActive && !newestActive.IsZero() && !newestActive.After(query.ActiveBefore)
}

// DeleteDomain implements ports.DomainStore.
func (s *view) DeleteDomain(ctx context.Context, orgID model.OrgID, id model.DomainID) error {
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
	s.removeDomain(id)
	return nil
}
