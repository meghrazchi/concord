package domain

import (
	"context"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Audit actions of click and open tracking.
const (
	// ActionTracking is a customer turning tracking on or off for a domain.
	ActionTracking = "domain.tracking"
	// ActionTrackingCertificate is platform staff recording whether the
	// certificate of a domain's tracking host is installed.
	ActionTrackingCertificate = "domain.tracking_certificate"
)

// trackingLabel is the label of the tracking host below a domain.
const trackingLabel = "links"

// TrackingEnabled reports whether the platform offers click and open
// tracking: a tracking host customers can point links.<domain> at
// (CONCORD_DNS_TRACKING_HOST) is configured.
func (c Config) TrackingEnabled() bool { return c.TrackingHost != "" }

// trackingRecord is the optional links.<domain> CNAME of the plan.
func (c Config) trackingRecord(domain model.Domain) model.DNSRecord {
	return model.DNSRecord{
		Purpose: model.DNSTracking, Type: model.DNSTypeCNAME, Name: trackingLabel + "." + domain.Name,
		Value: c.TrackingHost, TTL: c.TTL,
	}
}

// trackingHostVerified reports whether the stored check of the domain's
// links.<domain> CNAME is verified.
func trackingHostVerified(checks []model.DNSCheck) bool {
	for i := range checks {
		if checks[i].Record.Purpose == model.DNSTracking {
			return checks[i].Status == model.DNSCheckVerified
		}
	}
	return false
}

// switchTracking turns tracking on or off. Turning it on needs a platform
// that offers it, the verified links.<domain> CNAME and the installed
// certificate (reason TRACKING_NOT_READY otherwise); tracking is opt-in, off
// until then and for every existing domain. Turning it off always works.
// Links already delivered keep working until their tokens expire; the core
// just stops recording events and stops rewriting new messages.
func (s *Service) switchTracking(ctx context.Context, principal model.Principal, id model.DomainID, enabled bool) (model.Domain, error) {
	if enabled && !s.cfg.TrackingEnabled() {
		return model.Domain{}, fmt.Errorf("domain: %w", model.Invalid("tracking_enabled", "click and open tracking is not available on this platform"))
	}
	var updated model.Domain
	err := s.tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		locked, err := current(ctx, tx, principal.OrgID, id)
		if err != nil {
			return err
		}
		updated = locked
		switch {
		case locked.Status == model.DomainSuspended:
			return fmt.Errorf("the platform suspended this domain: %w", model.ErrPermissionDenied)
		case locked.TrackingEnabled == enabled:
			return nil
		case enabled:
			if err := s.checkTrackingReady(ctx, tx, locked); err != nil {
				return err
			}
		}
		if updated, err = tx.Domains.SetTrackingEnabled(ctx, principal.OrgID, id, enabled); err != nil {
			return fmt.Errorf("set tracking: %w", err)
		}
		_, err = s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionTracking})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return model.Domain{}, fmt.Errorf("domain: update: %w", err)
	}
	return updated, nil
}

// checkTrackingReady refuses to turn tracking on before its preconditions
// hold, with a message that says which one is missing.
func (s *Service) checkTrackingReady(ctx context.Context, tx ports.Stores, dom model.Domain) error {
	checks, err := tx.Domains.ListDNSChecks(ctx, dom.OrgID, dom.ID)
	if err != nil {
		return fmt.Errorf("dns checks: %w", err)
	}
	host := trackingLabel + "." + dom.Name
	switch {
	case !trackingHostVerified(checks):
		return model.Reject(reason.TrackingNotReady, //nolint:wrapcheck // a rejection carries its own reason code.
			"Publish the CNAME "+host+" -> "+s.cfg.TrackingHost+" and verify the domain, then turn tracking on.")
	case !dom.TrackingCertificateReady && s.certificates != nil && s.certificates.Enabled():
		return model.Reject(reason.TrackingNotReady, //nolint:wrapcheck // a rejection carries its own reason code.
			"The platform is issuing the certificate for "+host+" now; it takes a few minutes after the CNAME verifies. Try again shortly.")
	case !dom.TrackingCertificateReady:
		return model.Reject(reason.TrackingNotReady, //nolint:wrapcheck // a rejection carries its own reason code.
			"The certificate for "+host+" is not installed yet; the platform sets it up per domain. Ask support, then turn tracking on.")
	default:
		return nil
	}
}

// SetTrackingCertificate records whether the certificate of the tracking
// host of the domain named name is installed. It is the platform staff
// action behind AdminService.SetDomainTrackingCertificate, for a platform
// without certificate automation (staff install the certificate and call
// this); with automation on (CONCORD_EDGE_CERTIFICATES) the certificate
// service owns the flag and this refuses with model.ErrInvalid. It is audited in the domain's organization with
// service as the actor. Errors: model.ErrInvalid for a malformed name;
// model.ErrNotFound for an unknown domain.
func (s *Service) SetTrackingCertificate(ctx context.Context, name string, ready bool, service, requestID string) (model.Domain, error) {
	if s.certificates != nil && s.certificates.Enabled() {
		return model.Domain{}, fmt.Errorf("domain: %w", model.Invalid("ready", "the certificate of the tracking host is managed automatically on this platform"))
	}
	normalized, err := NormalizeName(name)
	if err != nil || normalized != name {
		return model.Domain{}, fmt.Errorf("domain: %w", model.Invalid("domain", "must be a lower-case domain name"))
	}
	found, err := s.domains.LookupDomainByName(ctx, normalized)
	if err != nil {
		return model.Domain{}, fmt.Errorf("domain: lookup: %w", err)
	}
	var updated model.Domain
	err = s.tx.InTenantTx(ctx, found.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if updated, err = tx.Domains.SetTrackingCertificateReady(ctx, found.OrgID, found.ID, ready); err != nil {
			return fmt.Errorf("set certificate: %w", err)
		}
		_, err = s.audit.RecordService(ctx, tx.Audit, found.OrgID, service, audit.Entry{Action: ActionTrackingCertificate, RequestID: requestID})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return model.Domain{}, fmt.Errorf("domain: tracking certificate: %w", err)
	}
	return updated, nil
}
