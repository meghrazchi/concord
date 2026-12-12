package certificate

import (
	"context"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Sync reconciles the certificate rows of one domain with its stored DNS
// checks, inside the transaction that wrote them (the DNS reconciler's check
// and a customer's verify call it). A host whose CNAME to the platform is
// verified is wanted; a host that was wanted and is not any more (the
// customer removed the CNAME, the domain is paused or suspended) loses its
// row and certificate. The tracking readiness follows: ready exactly while
// the links host holds a valid certificate. With automation off it does
// nothing, so the manual flag keeps its owner.
func (s *Service) Sync(ctx context.Context, tx ports.Stores, domain model.Domain, checks []model.DNSCheck) error {
	if !s.cfg.Enabled {
		return nil
	}
	wanted, err := s.wantedHosts(ctx, tx, domain, checks)
	if err != nil {
		return err
	}
	existing, err := tx.Certificates.ListCertificates(ctx, domain.OrgID, domain.ID)
	if err != nil {
		return fmt.Errorf("certificate: list: %w", err)
	}
	now := s.clock.Now()
	trackingValid := false
	for i := range existing {
		c := &existing[i]
		if _, keep := wanted[c.Host]; !keep {
			if err := tx.Certificates.DeleteCertificate(ctx, domain.OrgID, c.Host); err != nil {
				return fmt.Errorf("certificate: delete: %w", err)
			}
			continue
		}
		trackingValid = trackingValid || (c.Purpose == model.CertificateTracking && c.ValidAt(now))
	}
	for host, purpose := range wanted {
		if err := tx.Certificates.WantCertificate(ctx, domain.OrgID, domain.ID, host, purpose, now); err != nil {
			return fmt.Errorf("certificate: want: %w", err)
		}
	}
	if err := s.setTrackingReady(ctx, tx, domain.OrgID, domain.ID, trackingValid); err != nil {
		return err
	}
	return nil
}

// hostFor reports whether host is one of the hosts the plan gives domain for
// purpose: <label>.<domain> with a label of that purpose.
func hostFor(host, domainName string, purpose model.CertificatePurpose) bool {
	p, name, ok := splitHost(host)
	return ok && p == purpose && name == domainName
}

// setTrackingReady writes the automatic readiness of click and open tracking
// when it differs from the stored flag.
func (s *Service) setTrackingReady(ctx context.Context, tx ports.Stores, orgID model.OrgID, id model.DomainID, ready bool) error {
	domain, err := tx.Domains.GetDomain(ctx, orgID, id)
	if err != nil {
		return fmt.Errorf("certificate: domain: %w", err)
	}
	if domain.TrackingCertificateReady == ready {
		return nil
	}
	if _, err := tx.Domains.SetTrackingCertificateReady(ctx, orgID, id, ready); err != nil {
		return fmt.Errorf("certificate: set readiness: %w", err)
	}
	return nil
}

// wantedHosts are the hosts of domain whose CNAME to the platform is
// verified, while the organization and the domain may be served.
func (s *Service) wantedHosts(ctx context.Context, tx ports.Stores, domain model.Domain, checks []model.DNSCheck) (map[string]model.CertificatePurpose, error) {
	org, err := tx.Organizations.GetOrganization(ctx, domain.OrgID)
	if err != nil {
		return nil, fmt.Errorf("certificate: organization: %w", err)
	}
	wanted := map[string]model.CertificatePurpose{}
	if org.Locked() || !domain.Status.CanSend() || domain.VerifiedAt.IsZero() {
		return wanted, nil
	}
	for i := range checks {
		rec := checks[i].Record
		purpose := recordPurposeOf(rec.Purpose)
		if rec.Type == model.DNSTypeCNAME && purpose != "" && s.cfg.offers(purpose) && checks[i].Status == model.DNSCheckVerified && hostFor(rec.Name, domain.Name, purpose) {
			wanted[rec.Name] = purpose
		}
	}
	return wanted, nil
}
