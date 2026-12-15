// Package certificate is the Mail Core's side of per-customer-domain TLS
// certificates (ADR-022 addendum "Per-domain certificates"). The edge role of
// concord-api obtains certificates from an ACME server and serves them; the
// core, as the only owner of tenant state, decides which hosts may have one,
// stores the certificates encrypted, keeps the issuance lease and the ACME
// rate limits, and owns the readiness flag of the tracking host.
//
// The decision is the security boundary. A host is allowed only when it is
// exactly mta-sts., links., autoconfig. or autodiscover. plus a registered
// domain, the domain is active, its organization is not locked, the CNAME of
// that exact host to the platform is verified, and the platform offers the
// purpose. Everything else is refused and any certificate held for it is
// removed. Private keys are sealed with the ports.KeyManager under
// model.CertificateKeyAAD, never logged, and returned only to the edge.
package certificate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/otel/metric"
	"golang.org/x/net/publicsuffix"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Default values of Config.
const (
	// DefaultRenewBefore is how long before expiry a certificate is renewed
	// (Let's Encrypt certificates live 90 days, so renewal starts at 60).
	DefaultRenewBefore = 30 * 24 * time.Hour
	// DefaultLeaseTTL bounds one order: the edge must finish within it.
	DefaultLeaseTTL = 10 * time.Minute
	// DefaultBackoffBase and DefaultBackoffMax bound the exponential backoff
	// after a failed order.
	DefaultBackoffBase = 5 * time.Minute
	DefaultBackoffMax  = 24 * time.Hour
	// DefaultRateLimitedBackoff is the least wait after the ACME server
	// answered with a rate limit.
	DefaultRateLimitedBackoff = time.Hour
	// DefaultOrdersPer3Hours stays under Let's Encrypt's 300 new orders per
	// account per 3 hours.
	DefaultOrdersPer3Hours = 150
	// DefaultOrdersPerDomainPerWeek stays under Let's Encrypt's 50
	// certificates per registered domain per week.
	DefaultOrdersPerDomainPerWeek = 40
	// MinRemainingValidity is the least validity a stored certificate has
	// left when it is accepted.
	MinRemainingValidity = 24 * time.Hour
)

// Config holds the platform values.
type Config struct {
	// Enabled turns certificate automation on (CONCORD_EDGE_CERTIFICATES).
	// Off, every host is refused (RefusalAutomationDisabled) and staff keep
	// the manual readiness flag.
	Enabled bool
	// MTASTSHost, TrackingHost and AutoconfigHost are the platform hosts the
	// customer CNAMEs point at. A purpose whose host is empty is not offered.
	MTASTSHost, TrackingHost, AutoconfigHost string
	// RenewBefore is the renewal window (DefaultRenewBefore when zero).
	RenewBefore time.Duration
	// LeaseTTL bounds one order (DefaultLeaseTTL when zero).
	LeaseTTL time.Duration
	// BackoffBase and BackoffMax bound the backoff after a failure.
	BackoffBase, BackoffMax time.Duration
	// RateLimitedBackoff is the least wait after an ACME rate limit.
	RateLimitedBackoff time.Duration
	// OrdersPer3Hours caps the platform's orders per 3 hours.
	OrdersPer3Hours int
	// OrdersPerDomainPerWeek caps the orders per registered domain and week.
	OrdersPerDomainPerWeek int
}

func (c Config) withDefaults() Config {
	setDuration := func(v *time.Duration, d time.Duration) {
		if *v <= 0 {
			*v = d
		}
	}
	setDuration(&c.RenewBefore, DefaultRenewBefore)
	setDuration(&c.LeaseTTL, DefaultLeaseTTL)
	setDuration(&c.BackoffBase, DefaultBackoffBase)
	setDuration(&c.BackoffMax, DefaultBackoffMax)
	setDuration(&c.RateLimitedBackoff, DefaultRateLimitedBackoff)
	if c.OrdersPer3Hours <= 0 {
		c.OrdersPer3Hours = DefaultOrdersPer3Hours
	}
	if c.OrdersPerDomainPerWeek <= 0 {
		c.OrdersPerDomainPerWeek = DefaultOrdersPerDomainPerWeek
	}
	return c
}

// offers reports whether the platform offers a purpose: its target host is
// configured.
func (c Config) offers(purpose model.CertificatePurpose) bool {
	targets := map[model.CertificatePurpose]string{
		model.CertificateMTASTS: c.MTASTSHost, model.CertificateTracking: c.TrackingHost, model.CertificateClientConfig: c.AutoconfigHost,
	}
	return targets[purpose] != ""
}

// hostLabels maps the first label of an allowed host to its purpose.
var hostLabels = map[string]model.CertificatePurpose{
	"mta-sts":      model.CertificateMTASTS,
	"links":        model.CertificateTracking,
	"autoconfig":   model.CertificateClientConfig,
	"autodiscover": model.CertificateClientConfig,
}

// Deps are the dependencies of Service.
type Deps struct {
	// Domains looks domains up by name across organizations.
	Domains ports.DomainStore
	// Organizations reads the organization of a host's domain.
	Organizations ports.OrganizationStore
	// Certificates is the platform view of the certificate store (the work
	// list); tenant work goes through Tx.
	Certificates ports.CertificateStore
	// Tx runs the tenant-scoped reads and writes.
	Tx ports.Transactor
	// Keys seals and opens private keys.
	Keys ports.KeyManager
	// Limiter enforces the ACME rate limits across replicas.
	Limiter ports.RateLimiter
	// Clock is the time source.
	Clock ports.Clock
	// Logger receives operational messages (never keys or host names of
	// customers' mail).
	Logger *slog.Logger
	// Meter records decisions and order outcomes; optional.
	Meter metric.Meter
	// Config holds the platform values.
	Config Config
}

// Service is the certificate use case. It is safe for concurrent use.
type Service struct {
	domains ports.DomainStore
	orgs    ports.OrganizationStore
	certs   ports.CertificateStore
	tx      ports.Transactor
	keys    ports.KeyManager
	limiter ports.RateLimiter
	clock   ports.Clock
	log     *slog.Logger
	cfg     Config
	metrics *metrics
}

// New returns the certificate service.
func New(deps Deps) (*Service, error) {
	if deps.Domains == nil || deps.Organizations == nil || deps.Certificates == nil || deps.Tx == nil ||
		deps.Keys == nil || deps.Limiter == nil || deps.Clock == nil || deps.Logger == nil {
		return nil, errors.New("certificate: Domains, Organizations, Certificates, Tx, Keys, Limiter, Clock and Logger are required")
	}
	m, err := newMetrics(deps.Meter)
	if err != nil {
		return nil, err
	}
	return &Service{
		domains: deps.Domains, orgs: deps.Organizations, certs: deps.Certificates, tx: deps.Tx,
		keys: deps.Keys, limiter: deps.Limiter, clock: deps.Clock, log: deps.Logger,
		cfg: deps.Config.withDefaults(), metrics: m,
	}, nil
}

// Enabled reports whether certificate automation is on.
func (s *Service) Enabled() bool { return s.cfg.Enabled }

// splitHost splits an allowed host into its purpose and the domain name it
// belongs to. Only a lower-case A-label name of the form <label>.<domain>
// with a known label qualifies: no wildcard, no IP address, no trailing dot,
// no upper case, nothing longer than a DNS name.
func splitHost(host string) (model.CertificatePurpose, string, bool) {
	if host == "" || len(host) > 253 || host != strings.ToLower(host) || strings.HasSuffix(host, ".") ||
		strings.ContainsAny(host, "*:/ \t\r\n\x00") {
		return "", "", false
	}
	label, domain, found := strings.Cut(host, ".")
	purpose, known := hostLabels[label]
	if !found || !known || !strings.Contains(domain, ".") {
		return "", "", false
	}
	if suffix, _ := publicsuffix.PublicSuffix(domain); suffix == domain {
		return "", "", false
	}
	return purpose, domain, true
}

// Decide answers whether the edge may obtain and serve a certificate for
// host. It changes nothing. Errors are infrastructure failures
// (model.ErrUnavailable); every refusal is a decision.
func (s *Service) Decide(ctx context.Context, host string) (model.CertificateDecision, error) {
	decision, err := s.evaluate(ctx, host)
	if err == nil {
		s.metrics.decision(ctx, decision)
	}
	return decision, err
}

func refused(why model.CertificateRefusal) model.CertificateDecision {
	return model.CertificateDecision{Refusal: why}
}

func (s *Service) evaluate(ctx context.Context, host string) (model.CertificateDecision, error) {
	if !s.cfg.Enabled {
		return refused(model.RefusalAutomationDisabled), nil
	}
	purpose, domainName, ok := splitHost(host)
	if !ok {
		return refused(model.RefusalInvalidHost), nil
	}
	if !s.cfg.offers(purpose) {
		return refused(model.RefusalPurposeDisabled), nil
	}
	domain, err := s.domains.LookupDomainByName(ctx, domainName)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return refused(model.RefusalUnknownDomain), nil
	case err != nil:
		return model.CertificateDecision{}, fmt.Errorf("certificate: domain lookup: %w", err)
	}
	org, err := s.orgs.GetOrganization(ctx, domain.OrgID)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return refused(model.RefusalOrganizationInactive), nil
	case err != nil:
		return model.CertificateDecision{}, fmt.Errorf("certificate: organization lookup: %w", err)
	case org.Locked():
		return refused(model.RefusalOrganizationInactive), nil
	}
	if !domain.Status.CanSend() || domain.VerifiedAt.IsZero() {
		return refused(model.RefusalDomainInactive), nil
	}
	var checks []model.DNSCheck
	err = s.tx.InTenantTx(ctx, domain.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		checks, err = tx.Domains.ListDNSChecks(ctx, domain.OrgID, domain.ID)
		return wrapStore("checks", err)
	})
	switch {
	case errors.Is(err, model.ErrNotFound):
		return refused(model.RefusalUnknownDomain), nil
	case err != nil:
		return model.CertificateDecision{}, fmt.Errorf("certificate: dns checks: %w", err)
	}
	if !hostVerified(checks, host, purpose) {
		return refused(model.RefusalCNAMENotVerified), nil
	}
	return model.CertificateDecision{Allowed: true, Purpose: purpose, OrgID: domain.OrgID, DomainID: domain.ID}, nil
}

// hostVerified reports whether the stored check of the CNAME of exactly host
// is verified.
func hostVerified(checks []model.DNSCheck, host string, purpose model.CertificatePurpose) bool {
	for i := range checks {
		rec := checks[i].Record
		if rec.Type == model.DNSTypeCNAME && rec.Name == host && recordPurposeOf(rec.Purpose) == purpose {
			return checks[i].Status == model.DNSCheckVerified
		}
	}
	return false
}

// certificatePurposes maps the DNS record purpose of a CNAME to the
// certificate purpose it needs; other record purposes need none.
var certificatePurposes = map[model.DNSRecordPurpose]model.CertificatePurpose{
	model.DNSMTASTS: model.CertificateMTASTS, model.DNSTracking: model.CertificateTracking, model.DNSClientConfig: model.CertificateClientConfig,
}

func recordPurposeOf(p model.DNSRecordPurpose) model.CertificatePurpose {
	return certificatePurposes[p]
}

// Authorize is Decide plus the removal that makes a refusal final: a host
// the core refuses loses the certificate it held, so nothing sealed is kept
// for a deleted, suspended or unverified host.
func (s *Service) Authorize(ctx context.Context, host string) (model.CertificateDecision, error) {
	decision, err := s.Decide(ctx, host)
	if err != nil || decision.Allowed {
		return decision, err
	}
	if err := s.revoke(ctx, host); err != nil {
		return model.CertificateDecision{}, err
	}
	return decision, nil
}

// revoke removes the stored certificate of host, whichever organization owns
// it, and withdraws the tracking readiness when it was the tracking host's.
func (s *Service) revoke(ctx context.Context, host string) error {
	purpose, domainName, ok := splitHost(host)
	if !ok {
		return nil
	}
	domain, err := s.domains.LookupDomainByName(ctx, domainName)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return nil
	case err != nil:
		return fmt.Errorf("certificate: domain lookup: %w", err)
	}
	err = s.tx.InTenantTx(ctx, domain.OrgID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Certificates.DeleteCertificate(ctx, domain.OrgID, host); err != nil {
			return fmt.Errorf("delete: %w", err)
		}
		if purpose == model.CertificateTracking {
			return s.setTrackingReady(ctx, tx, domain.OrgID, domain.ID, false)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("certificate: revoke: %w", err)
	}
	return nil
}

// registeredDomain returns the registrable domain of host (the unit of the
// ACME server's per-domain limits), or host itself without one.
func registeredDomain(host string) string {
	registered, _ := publicsuffix.EffectiveTLDPlusOne(host) //nolint:errcheck,gosec // empty for a bare public suffix, and host is used then
	return cmp.Or(registered, host)
}
