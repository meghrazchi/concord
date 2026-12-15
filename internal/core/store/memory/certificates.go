package memory

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

func cloneCertificate(c model.Certificate) model.Certificate {
	c.KeySealed = slices.Clone(c.KeySealed)
	return c
}

// certificate must be called with s.mu held.
func (s *view) certificate(orgID model.OrgID, host string) (model.Certificate, error) {
	c, ok := s.certificates[host]
	if !ok || c.OrgID != orgID {
		return model.Certificate{}, notFound("certificate")
	}
	return c, nil
}

// WantCertificate implements ports.CertificateStore.
func (s *view) WantCertificate(ctx context.Context, orgID model.OrgID, domainID model.DomainID, host string, purpose model.CertificatePurpose, createdAt time.Time) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if host == "" || !purpose.Valid() {
		return model.Invalid("host", "a host and a known purpose are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.domain(orgID, domainID); err != nil {
		return err
	}
	if existing, ok := s.certificates[host]; ok {
		if existing.OrgID != orgID || existing.DomainID != domainID {
			return conflict("certificate host")
		}
		return nil
	}
	s.certificates[host] = model.Certificate{OrgID: orgID, DomainID: domainID, Host: host, Purpose: purpose, CreatedAt: createdAt}
	return nil
}

// GetCertificate implements ports.CertificateStore.
func (s *view) GetCertificate(ctx context.Context, orgID model.OrgID, host string) (model.Certificate, error) {
	if err := s.live(ctx); err != nil {
		return model.Certificate{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Certificate{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, err := s.certificate(orgID, host)
	if err != nil {
		return model.Certificate{}, err
	}
	return cloneCertificate(c), nil
}

// ListCertificates implements ports.CertificateStore.
func (s *view) ListCertificates(ctx context.Context, orgID model.OrgID, domainID model.DomainID) ([]model.Certificate, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if err := s.scope(orgID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, err := s.domain(orgID, domainID); err != nil {
		return nil, err
	}
	var out []model.Certificate
	for host := range s.certificates {
		if c := s.certificates[host]; c.OrgID == orgID && c.DomainID == domainID {
			out = append(out, cloneCertificate(c))
		}
	}
	slices.SortFunc(out, func(a, b model.Certificate) int { return strings.Compare(a.Host, b.Host) })
	return out, nil
}

// LeaseCertificate implements ports.CertificateStore.
func (s *view) LeaseCertificate(ctx context.Context, orgID model.OrgID, host, leaseID string, now, until time.Time) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if leaseID == "" || !until.After(now) {
		return model.Invalid("lease", "a lease needs an ID and an end after now")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.certificate(orgID, host)
	if err != nil {
		return err
	}
	if c.LeaseHeldAt(now) {
		return conflict("certificate lease")
	}
	c.LeaseID, c.LeaseUntil = leaseID, until
	s.certificates[host] = c
	return nil
}

// ownLease must be called with s.mu held.
func (s *view) ownLease(orgID model.OrgID, host, leaseID string, now time.Time) (model.Certificate, error) {
	c, err := s.certificate(orgID, host)
	if err != nil {
		return model.Certificate{}, err
	}
	if leaseID == "" || c.LeaseID != leaseID || !now.Before(c.LeaseUntil) {
		return model.Certificate{}, conflict("certificate lease")
	}
	return c, nil
}

// SaveCertificate implements ports.CertificateStore.
func (s *view) SaveCertificate(ctx context.Context, orgID model.OrgID, host, leaseID string, issued model.IssuedCertificate) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if issued.ChainPEM == "" || len(issued.KeySealed) == 0 || !issued.NotAfter.After(issued.NotBefore) {
		return model.Invalid("certificate", "a chain, a sealed key and a validity are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.ownLease(orgID, host, leaseID, issued.At)
	if err != nil {
		return err
	}
	c.ChainPEM, c.KeySealed = issued.ChainPEM, slices.Clone(issued.KeySealed)
	c.NotBefore, c.NotAfter, c.IssuedAt = issued.NotBefore, issued.NotAfter, issued.At
	c.LeaseID, c.LeaseUntil = "", time.Time{}
	c.Failures, c.NextAttemptAt, c.LastFailure = 0, time.Time{}, ""
	s.certificates[host] = c
	return nil
}

// FailCertificate implements ports.CertificateStore.
func (s *view) FailCertificate(ctx context.Context, orgID model.OrgID, host, leaseID string, failure model.CertificateFailureRecord) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if !failure.Failure.Valid() {
		return model.Invalid("failure", "unknown failure class")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The lease may have just expired; only its ownership matters here.
	c, err := s.certificate(orgID, host)
	if err != nil {
		return err
	}
	if leaseID == "" || c.LeaseID != leaseID {
		return conflict("certificate lease")
	}
	c.Failures++
	c.LastFailure, c.NextAttemptAt = string(failure.Failure), failure.NextAttemptAt
	c.LeaseID, c.LeaseUntil = "", time.Time{}
	s.certificates[host] = c
	return nil
}

// DeleteCertificate implements ports.CertificateStore.
func (s *view) DeleteCertificate(ctx context.Context, orgID model.OrgID, host string) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.certificates[host]; ok && c.OrgID == orgID {
		delete(s.certificates, host)
	}
	return nil
}

// ListCertificateWork implements ports.CertificateStore.
func (s *view) ListCertificateWork(ctx context.Context, now, renewBefore time.Time, limit int) ([]model.CertificateWork, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, model.Invalid("limit", "must be positive")
	}
	s.mu.RLock()
	var due []model.CertificateWork
	for host := range s.certificates {
		c := s.certificates[host]
		switch {
		case s.tenant != "" && c.OrgID != s.tenant,
			c.NextAttemptAt.After(now), c.LeaseHeldAt(now),
			c.HasCertificate() && c.NotAfter.After(renewBefore):
			continue
		}
		due = append(due, model.CertificateWork{OrgID: c.OrgID, Host: c.Host, NotAfter: c.NotAfter})
	}
	s.mu.RUnlock()
	slices.SortFunc(due, func(a, b model.CertificateWork) int {
		switch {
		case a.NotAfter.IsZero() != b.NotAfter.IsZero():
			if a.NotAfter.IsZero() {
				return -1
			}
			return 1
		case !a.NotAfter.Equal(b.NotAfter):
			return a.NotAfter.Compare(b.NotAfter)
		default:
			return strings.Compare(a.Host, b.Host)
		}
	})
	if len(due) > limit {
		due = due[:limit]
	}
	return due, nil
}
