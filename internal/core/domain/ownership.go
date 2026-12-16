package domain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/settings"
)

// inheritedObserved is what the check of an inherited ownership record shows.
const inheritedObserved = "inherited from a verified parent domain"

// ownershipCheck returns the ownership check among checks.
func ownershipCheck(checks []model.DNSCheck) (model.DNSCheck, bool) {
	for i := range checks {
		if checks[i].Record.Purpose == model.DNSOwnership {
			return checks[i], true
		}
	}
	return model.DNSCheck{}, false
}

// trackOwnership keeps the ownership countdown of domain in step with the
// checks of its next status (docs/DNS.md, "Domain claiming"): while an
// active or degraded domain's ownership record is missing or wrong, the
// first such check records OwnershipMissingSince; a verified record clears
// it. A temporary lookup error changes nothing. lost reports that the
// record stayed missing for Config.OwnershipLossAfter, so the caller pauses
// the domain. Domains in any other status carry no countdown.
func (s *Service) trackOwnership(ctx context.Context, tx ports.Stores, domain model.Domain, next model.DomainStatus,
	checks []model.DNSCheck, now time.Time,
) (updated model.Domain, lost bool, err error) {
	want := domain.OwnershipMissingSince
	check, found := ownershipCheck(checks)
	switch {
	case next != model.DomainActive && next != model.DomainDegradedDNS:
		want = time.Time{}
	case !found || check.Status == model.DNSCheckVerified:
		want = time.Time{}
	case check.Status == model.DNSCheckMissing || check.Status == model.DNSCheckMismatch:
		if want.IsZero() {
			want = now
		}
	}
	if !want.Equal(domain.OwnershipMissingSince) {
		if domain, err = tx.Domains.SetOwnershipMissingSince(ctx, domain.OrgID, domain.ID, want); err != nil {
			return model.Domain{}, false, fmt.Errorf("domain: ownership countdown: %w", err)
		}
	}
	lost = !want.IsZero() && now.Sub(want) >= s.cfg.OwnershipLossAfter
	return domain, lost, nil
}

// inheritOwnership marks the ownership check of a subdomain verified while
// its parent stays verified (setting domains.inherit_parent_ownership). A
// subdomain that also publishes a token of its own verifies the usual way.
// Every other record still has to verify.
func (s *Service) inheritOwnership(ctx context.Context, domain model.Domain, checks []model.DNSCheck) {
	if !domain.OwnershipInherited {
		return
	}
	for i := range checks {
		if checks[i].Record.Purpose != model.DNSOwnership || checks[i].Status == model.DNSCheckVerified {
			continue
		}
		if !s.verifiedParent(ctx, domain.OrgID, domain.Name) {
			return
		}
		checks[i].Status, checks[i].Observed, checks[i].Fix = model.DNSCheckVerified, []string{inheritedObserved}, ""
	}
}

// inheritsParent reports whether a new domain called name takes its
// ownership from a verified parent: the catalog allows it for the
// organization and a parent of the organization is verified.
func (s *Service) inheritsParent(ctx context.Context, orgID model.OrgID, name string) bool {
	return s.verifiedParent(ctx, orgID, name) && s.inheritanceEnabled(ctx, orgID)
}

// inheritanceEnabled reads domains.inherit_parent_ownership. Without a
// catalog the default (on) applies; a failed read switches it off, since
// inheritance loosens verification.
func (s *Service) inheritanceEnabled(ctx context.Context, orgID model.OrgID) bool {
	if s.settings == nil {
		return true
	}
	enabled, err := s.settings.Bool(ctx, orgID, settings.KeyInheritParentOwnership)
	if err != nil {
		s.log.WarnContext(ctx, "domain: the inheritance setting could not be read; subdomain inheritance is off",
			"org_id", string(orgID), "error", err)
		return false
	}
	return enabled
}

// verifiedParent reports whether the organization has a verified ancestor of
// name: a domain of its own below the registrable domain, in status active
// or degraded_dns, that has verified its ownership. The ancestors are read
// without a transaction and only for the organization itself.
func (s *Service) verifiedParent(ctx context.Context, orgID model.OrgID, name string) bool {
	for _, ancestor := range ancestors(name) {
		parent, err := s.domains.GetDomainByName(ctx, orgID, ancestor)
		switch {
		case err == nil:
			if parent.Status.CanSend() && !parent.VerifiedAt.IsZero() {
				return true
			}
		case !errors.Is(err, model.ErrNotFound):
			s.log.WarnContext(ctx, "domain: a parent domain could not be read; the subdomain does not inherit",
				"org_id", string(orgID), "error", err)
			return false
		}
	}
	return false
}

// ancestors returns the parents of name, nearest first, down to (and
// including) the registrable domain: "a.b.example.com" gives "b.example.com"
// and "example.com".
func ancestors(name string) []string {
	root := registrable(name)
	var out []string
	for rest := name; ; {
		_, parent, ok := strings.Cut(rest, ".")
		if !ok || !within(parent, root) {
			return out
		}
		out = append(out, parent)
		rest = parent
	}
}

// ownershipProof reports whether token is published at _concord.<name> now,
// as a TXT or as the CNAME form, using the same verifier as a domain's own
// ownership check. A lookup that fails temporarily is an error, never a
// "no".
func (s *Service) ownershipProof(ctx context.Context, name, token string) (bool, error) {
	if s.resolver == nil {
		return false, fmt.Errorf("domain: no DNS resolver configured: %w", model.ErrUnavailable)
	}
	lookupCtx, cancel := context.WithTimeout(ctx, VerifyTimeout)
	defer cancel()
	check := newChecker(s.resolver, s.cfg, s.clock.Now()).check(lookupCtx, s.cfg.OwnershipRecord(name, token))
	switch check.Status {
	case model.DNSCheckVerified:
		return true, nil
	case model.DNSCheckError:
		return false, fmt.Errorf("domain: the ownership record could not be looked up: %w", model.ErrUnavailable)
	default:
		return false, nil
	}
}
