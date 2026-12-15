package domain

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"golang.org/x/net/publicsuffix"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// ActionBIMI is a customer changing the BIMI logo or certificate URL of a
// domain.
const ActionBIMI = "domain.bimi"

const (
	// bimiRecordLabel is the label of the BIMI record below a domain: the
	// default selector, then _bimi.
	bimiRecordLabel = "default._bimi"
	// MaxBIMIURLLength bounds a BIMI logo or certificate URL. Both go into
	// one TXT record, which providers split into 255-byte strings.
	MaxBIMIURLLength = 1024
	// bimiURLForbidden are the bytes that would end or break a tag of the
	// BIMI record: the quotes of a TXT value, the tag separator and escapes.
	bimiURLForbidden = "\"';\\<>"
)

// ValidateBIMIURL checks a BIMI logo or certificate URL named field and
// returns it unchanged. It must be an https URL of at most MaxBIMIURLLength
// printable ASCII bytes without quotes, semicolons, backslashes, user
// information, port or fragment, whose host is a public name (a domain
// below a public suffix: no IP address, "localhost" or private TLD such as
// ".local"). The core never fetches the URL, so nothing here reaches the
// network; a later step may validate the SVG itself.
func ValidateBIMIURL(field, raw string) (string, error) {
	if raw == "" || len(raw) > MaxBIMIURLLength {
		return "", model.Invalid(field, fmt.Sprintf("must be an https URL of at most %d characters", MaxBIMIURLLength))
	}
	for i := range len(raw) {
		if b := raw[i]; b <= ' ' || b >= 0x7f || strings.IndexByte(bimiURLForbidden, b) >= 0 {
			return "", model.Invalid(field, "must not contain spaces, quotes, semicolons, backslashes or non-ASCII characters")
		}
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", model.Invalid(field, "must be an https URL")
	}
	if parsed.User != nil || parsed.Port() != "" || parsed.Fragment != "" || strings.Contains(raw, "#") {
		return "", model.Invalid(field, "must not contain user information, a port or a fragment")
	}
	if !publicHostName(parsed.Hostname()) {
		return "", model.Invalid(field, "must use a public host name, not an IP address or a private name")
	}
	return raw, nil
}

// publicHostName reports whether host is a domain name below a public
// suffix, which excludes IP addresses, "localhost" and unlisted TLDs.
func publicHostName(host string) bool {
	name, err := NormalizeName(host)
	if err != nil || !strings.EqualFold(name, host) {
		return false
	}
	suffix, icann := publicsuffix.PublicSuffix(name)
	return icann || strings.Contains(suffix, ".")
}

// bimiValue is the TXT value of the BIMI record: v, the logo and, when set,
// the certificate.
func bimiValue(logoURL, certificateURL string) string {
	value := "v=BIMI1; l=" + logoURL + ";"
	if certificateURL != "" {
		value += " a=" + certificateURL + ";"
	}
	return value
}

// bimiMatches compares the l= and a= tags of a published BIMI record with
// the expected value; a missing a= equals an empty one.
func bimiMatches(want string) func(string) bool {
	wantTags := parseTags(want)
	return func(got string) bool {
		tags := parseTags(got)
		return strings.EqualFold(tags["v"], "BIMI1") && tags["l"] == wantTags["l"] && tags["a"] == wantTags["a"]
	}
}

// bimiWithholdReason says why the observed DMARC records of a domain do
// not allow BIMI, or "" when DMARC is enforced: exactly one record with
// p=quarantine or p=reject and no pct below 100.
func bimiWithholdReason(dmarc []string) string {
	switch len(dmarc) {
	case 0:
		return "the DMARC record of the domain has not been verified yet. Publish the DMARC record of the plan and verify the domain, then raise the policy"
	case 1:
	default:
		return "the domain has more than one DMARC record. Keep exactly one"
	}
	tags := parseTags(dmarc[0])
	policy := strings.ToLower(tags["p"])
	if policy != "quarantine" && policy != "reject" {
		return "the DMARC policy is not enforced (p=" + policy + "). Move DMARC to p=quarantine or p=reject"
	}
	if pct, set := tags["pct"]; set && pct != "100" {
		return "the DMARC policy applies to only part of the mail (pct=" + pct + "). Set pct=100"
	}
	return ""
}

// dmarcRecords returns the DMARC records the stored checks observed at the
// domain's _dmarc name.
func dmarcRecords(checks []model.DNSCheck) []string {
	var out []string
	for i := range checks {
		if checks[i].Record.Purpose != model.DNSDMARC {
			continue
		}
		for _, v := range checks[i].Observed {
			if tags := parseTags(v); strings.EqualFold(tags["v"], "DMARC1") && strings.HasPrefix(strings.TrimSpace(v), "v=") {
				out = append(out, v)
			}
		}
	}
	return out
}

// bimiPlan returns the BIMI record of domain, or the notice that says why
// the plan has none although a logo URL is set. Both are empty when the
// domain has no logo URL. DMARC enforcement is read from the stored checks:
// the plan changes at the first verification after DMARC reaches
// enforcement, and drops BIMI again at the first one after it lapses.
func (s *Service) bimiPlan(ctx context.Context, domain model.Domain) (rec *model.DNSRecord, notice string, err error) {
	if domain.BIMILogoURL == "" {
		return nil, "", nil
	}
	checks, err := s.domains.ListDNSChecks(ctx, domain.OrgID, domain.ID)
	if err != nil {
		return nil, "", fmt.Errorf("domain: dns checks: %w", err)
	}
	if why := bimiWithholdReason(dmarcRecords(checks)); why != "" {
		return nil, "BIMI is withheld from the plan: " + why + ".", nil
	}
	return &model.DNSRecord{
		Purpose: model.DNSBIMI, Type: model.DNSTypeTXT, Name: bimiRecordLabel + "." + domain.Name,
		Value: bimiValue(domain.BIMILogoURL, domain.BIMICertificateURL), TTL: s.cfg.TTL,
	}, "", nil
}

// BIMINotice returns why domain's plan has no BIMI record although it has
// a logo URL, or "" when the record is in the plan or BIMI is not set up.
// It is for use cases that checked the principal themselves.
func (s *Service) BIMINotice(ctx context.Context, domain model.Domain) (string, error) {
	_, notice, err := s.bimiPlan(ctx, domain)
	return notice, err
}

// BIMISettings is the BIMI change of an Update. A nil field leaves the
// setting; an empty string removes it.
type BIMISettings struct {
	// LogoURL is the wanted logo URL.
	LogoURL *string
	// CertificateURL is the wanted VMC or CMC certificate URL.
	CertificateURL *string
}

// set reports whether the change touches either URL.
func (b BIMISettings) set() bool { return b.LogoURL != nil || b.CertificateURL != nil }

// resolve returns the URLs a domain holding current has after the change,
// validated: a certificate needs a logo, and removing the logo removes the
// certificate.
func (b BIMISettings) resolve(current model.Domain) (logoURL, certificateURL string, err error) {
	logoURL, certificateURL = current.BIMILogoURL, current.BIMICertificateURL
	if b.LogoURL != nil {
		logoURL = *b.LogoURL
		if logoURL == "" {
			certificateURL = ""
		}
	}
	if b.CertificateURL != nil {
		certificateURL = *b.CertificateURL
	}
	if logoURL != "" {
		if _, err = ValidateBIMIURL("bimi_logo_url", logoURL); err != nil {
			return "", "", err
		}
	}
	if certificateURL == "" {
		return logoURL, "", nil
	}
	if logoURL == "" {
		return "", "", model.Invalid("bimi_certificate_url", "needs a bimi_logo_url")
	}
	if _, err = ValidateBIMIURL("bimi_certificate_url", certificateURL); err != nil {
		return "", "", err
	}
	return logoURL, certificateURL, nil
}

// switchBIMI sets the domain's BIMI URLs. The URLs are only validated, never
// fetched, and the plan decides whether the record is published (it is
// withheld until DMARC is enforced). Setting the stored values again
// changes nothing.
func (s *Service) switchBIMI(ctx context.Context, principal model.Principal, id model.DomainID, change BIMISettings) (model.Domain, error) {
	var updated model.Domain
	err := s.tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		locked, err := current(ctx, tx, principal.OrgID, id)
		if err != nil {
			return err
		}
		updated = locked
		if locked.Status == model.DomainSuspended {
			return fmt.Errorf("the platform suspended this domain: %w", model.ErrPermissionDenied)
		}
		logoURL, certificateURL, err := change.resolve(locked)
		if err != nil {
			return err
		}
		if logoURL == locked.BIMILogoURL && certificateURL == locked.BIMICertificateURL {
			return nil
		}
		if updated, err = tx.Domains.SetBIMI(ctx, principal.OrgID, id, logoURL, certificateURL); err != nil {
			return fmt.Errorf("set bimi: %w", err)
		}
		_, err = s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionBIMI})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return model.Domain{}, fmt.Errorf("domain: update: %w", err)
	}
	return updated, nil
}
