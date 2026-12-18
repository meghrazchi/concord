// Package domain is the sending-domain use case: it registers customer
// domains with fresh DKIM keys, returns the DNS plan the customer publishes
// (docs/DNS.md §2), and verifies the published records through a
// ports.Resolver, moving the domain between pending, active and
// degraded_dns. Verification runs on demand (Verify) and on a schedule
// (Reconciler, the DNS drift loop); both audit every status transition and
// report it to ports.DomainEvents.
//
// DKIM private keys (RSA-2048 and Ed25519, dual signing) are generated per
// domain, sealed with the ports.KeyManager bound to model.DKIMKeyAAD and
// never leave the Mail Core in clear.
package domain

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Idempotency operation and audit action names.
const (
	OperationCreate = "domain.create"
	ActionCreate    = "domain.create"
	ActionVerify    = "domain.verify"
)

// VerifyTimeout bounds all DNS lookups of one verification.
const VerifyTimeout = 20 * time.Second

const verifyTokenBytes = 20

var tokenEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// Deps are the dependencies of Service.
type Deps struct {
	// Domains reads domains outside transactions.
	Domains ports.DomainStore
	// Tx runs writes atomically with their audit events.
	Tx ports.Transactor
	// Credentials ends the cached authentications of the credentials a
	// domain delete revoked (credential.Service).
	Credentials CredentialInvalidator
	// Idempotency reserves idempotency keys of Create.
	Idempotency ports.IdempotencyStore
	// Keys seals DKIM private keys. When nil, Create fails with
	// model.ErrUnavailable.
	Keys ports.KeyManager
	// Inbox reads whether a domain receives mail, for the mail-client DNS
	// records and autoconfig. When nil, no domain has inbound mail.
	Inbox ports.InboxStore
	// Disputes keeps domain disputes. When nil, disputes cannot be opened.
	Disputes ports.DomainDisputeStore
	// Resolver looks records up for Verify. When nil, Verify fails with
	// model.ErrUnavailable.
	Resolver ports.Resolver
	// IDs generates domain IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Audit records create and verify events.
	Audit *audit.Recorder
	// Logger receives operational messages.
	Logger *slog.Logger
	// Config holds the platform DNS values (defaults fill empty fields).
	Config Config
	// KeyGen generates DKIM keys (GenerateKeys when nil).
	KeyGen KeyGenerator
	// Events receives status transitions inside their transaction
	// (NoEvents when nil).
	Events ports.DomainEvents
	// KeyZone publishes the DKIM keys of delegated domains in the platform's
	// _dk zone. Required when Config.DelegatedZone is set; unused otherwise.
	KeyZone KeyZone
	// Meter records checks, failing records and transitions; optional (nil
	// records nothing).
	Meter metric.Meter
	// Settings reads the catalog setting domains.inherit_parent_ownership.
	// Nil means the catalog default (inheritance on); a read that fails
	// switches inheritance off for that call, because it loosens
	// verification.
	Settings BoolSettings
	// Certificates keeps the per-domain TLS certificate rows in step with
	// the stored DNS checks, and owns the readiness of the tracking
	// certificate when it is enabled (certificate.Service). Optional.
	Certificates CertificateAutomation
}

// CertificateAutomation is what the domain service needs of per-domain
// certificate automation (implemented by *certificate.Service).
type CertificateAutomation interface {
	// Enabled reports whether automation is on; when it is, it owns the
	// tracking certificate readiness and staff cannot set it.
	Enabled() bool
	// Sync reconciles the certificate rows of the domain with its stored
	// DNS checks inside the transaction that wrote them.
	Sync(ctx context.Context, tx ports.Stores, domain model.Domain, checks []model.DNSCheck) error
}

// BoolSettings reads bool settings of the catalog (implemented by
// *settings.Service).
type BoolSettings interface {
	// Bool resolves the bool setting key for the organization.
	Bool(ctx context.Context, orgID model.OrgID, key string) (bool, error)
}

// NoEvents is the ports.DomainEvents that ignores every transition.
type NoEvents struct{}

// DomainStatusChanged implements ports.DomainEvents.
func (NoEvents) DomainStatusChanged(context.Context, ports.Stores, model.DomainStatusChange) error {
	return nil
}

// DomainEnded implements ports.DomainEvents.
func (NoEvents) DomainEnded(context.Context, ports.Stores, model.DomainEnd) error { return nil }

// Service is the domain use case. It is safe for concurrent use.
type Service struct {
	domains      ports.DomainStore
	credentials  CredentialInvalidator
	inbox        ports.InboxStore
	tx           ports.Transactor
	keys         ports.KeyManager
	resolver     ports.Resolver
	ids          ports.IDGenerator
	clock        ports.Clock
	audit        *audit.Recorder
	log          *slog.Logger
	cfg          Config
	keyGen       KeyGenerator
	once         audit.Idempotent
	random       io.Reader
	platform     []string
	events       ports.DomainEvents
	metrics      *metrics
	keyZone      KeyZone
	settings     BoolSettings
	disputeStore ports.DomainDisputeStore
	// certificates is nil without certificate automation.
	certificates CertificateAutomation
	// rotating is set once a DKIM rotator exists (NewRotator): manual
	// rotations need one to ever switch.
	rotating atomic.Bool
}

// New returns the domain service.
func New(deps Deps) (*Service, error) {
	if deps.Domains == nil || deps.Credentials == nil || deps.Tx == nil || deps.Idempotency == nil || deps.IDs == nil || deps.Clock == nil || deps.Audit == nil || deps.Logger == nil {
		return nil, errors.New("domain: Domains, Credentials, Tx, Idempotency, IDs, Clock, Audit and Logger are required")
	}
	cfg := deps.Config.withDefaults()
	if cfg.DelegationEnabled() && deps.KeyZone == nil {
		return nil, errors.New("domain: delegated DKIM (Config.DelegatedZone) needs a KeyZone")
	}
	if deps.KeyGen == nil {
		deps.KeyGen = GenerateKeys
	}
	if deps.Events == nil {
		deps.Events = NoEvents{}
	}
	m, err := newMetrics(deps.Meter)
	if err != nil {
		return nil, err
	}
	s := &Service{
		events: deps.Events, metrics: m, keyZone: deps.KeyZone, settings: deps.Settings, disputeStore: deps.Disputes, certificates: deps.Certificates,
		domains: deps.Domains, credentials: deps.Credentials, inbox: deps.Inbox, tx: deps.Tx, keys: deps.Keys, resolver: deps.Resolver, ids: deps.IDs, clock: deps.Clock,
		audit: deps.Audit, log: deps.Logger, cfg: cfg, keyGen: deps.KeyGen, random: rand.Reader,
		once: audit.Idempotent{Store: deps.Idempotency, Tx: deps.Tx, Clock: deps.Clock},
	}
	for _, host := range append([]string{cfg.SPFInclude, cfg.ReturnPathHost, cfg.MTASTSHost}, cfg.MXHosts...) {
		s.platform = append(s.platform, registrable(host))
	}
	return s, nil
}

// syncCertificates keeps the certificate rows of domain in step with checks.
func (s *Service) syncCertificates(ctx context.Context, tx ports.Stores, domain model.Domain, checks []model.DNSCheck) error {
	if s.certificates == nil {
		return nil
	}
	if err := s.certificates.Sync(ctx, tx, domain, checks); err != nil {
		return fmt.Errorf("domain: certificates: %w", err)
	}
	return nil
}

// Config returns the effective DNS configuration.
func (s *Service) Config() Config { return s.cfg }

// CreateInput names a domain to register.
type CreateInput struct {
	// Name is the domain (U-label or A-label).
	Name string
	// IdempotencyKey makes retries return the same domain (optional).
	IdempotencyKey string
}

// Create registers a pending domain for the caller's organization with a
// verification token and DKIM keys, and returns it with its DNS plan.
// Requires dns:write and an unbound principal.
func (s *Service) Create(ctx context.Context, principal model.Principal, in CreateInput) (model.Domain, []model.DNSRecord, error) {
	if err := requireScope(principal, model.ScopeDNSWrite); err != nil {
		return model.Domain{}, nil, err
	}
	if principal.DomainID != "" {
		return model.Domain{}, nil, fmt.Errorf("a domain-bound key cannot add domains: %w", model.ErrPermissionDenied)
	}
	name, err := s.validateName(in.Name)
	if err != nil {
		return model.Domain{}, nil, err
	}
	if s.keys == nil {
		return model.Domain{}, nil, fmt.Errorf("domain: no key manager configured for DKIM keys: %w", model.ErrUnavailable)
	}
	holder, err := s.domains.LookupDomainByName(ctx, name)
	switch {
	case err == nil && holder.OrgID != principal.OrgID:
		// Another organization added the name. Never say which one.
		if !holder.VerifiedAt.IsZero() {
			return model.Domain{}, nil, alreadyVerified()
		}
		return s.startClaim(ctx, principal, name, in.IdempotencyKey)
	case err != nil && !errors.Is(err, model.ErrNotFound):
		return model.Domain{}, nil, fmt.Errorf("domain: lookup: %w", err)
	}
	inherited := s.inheritsParent(ctx, principal.OrgID, name)
	var created model.Domain
	var createdKeys []model.DKIMKey
	var plan []model.DNSRecord
	out, err := s.once.Run(ctx, principal.OrgID, OperationCreate, in.IdempotencyKey, audit.RequestHash(name),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			d, keys, err := s.provisionWithKeys(ctx, tx, principal.OrgID, name, model.DomainPending, provisionOptions{inherited: inherited})
			if err != nil {
				return "", nil, err
			}
			if _, err := s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionCreate}); err != nil {
				return "", nil, err //nolint:wrapcheck // audit errors are already wrapped
			}
			created, createdKeys, plan = d, keys, s.cfg.Plan(d, keys, s.clock.Now())
			return string(d.ID), nil, nil
		})
	if err != nil {
		return model.Domain{}, nil, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if out.Replayed {
		return s.planOrClaim(ctx, principal.OrgID, model.DomainID(out.ResourceID))
	}
	// Publish the keys of a delegated domain now, so its CNAMEs verify as
	// soon as the customer adds them. A failure is counted; the drift loop
	// publishes again (repairDelegatedKeys).
	if err := s.publishDelegatedKeys(ctx, created, createdKeys, sourceSwitch); err != nil {
		s.log.WarnContext(ctx, "delegated dkim keys not published at creation; the drift loop retries",
			"org_id", string(principal.OrgID), "domain_id", string(created.ID), "error", err)
	}
	return created, plan, nil
}

func (s *Service) validateName(raw string) (string, error) {
	name, err := NormalizeName(raw)
	if err != nil {
		return "", err
	}
	for _, base := range s.platform {
		if within(name, base) {
			return "", model.Invalid("name", "is a platform domain")
		}
	}
	return name, nil
}

// Provision creates domain name for orgID through tx with fresh DKIM keys,
// in the given status (pending for customers; active only for the dev seed).
// It is a platform operation: no principal check and no audit event.
func (s *Service) Provision(ctx context.Context, tx ports.Stores, orgID model.OrgID, name string, status model.DomainStatus) (model.Domain, error) {
	name, err := s.CheckProvision(name)
	if err != nil {
		return model.Domain{}, err
	}
	d, _, err := s.provisionWithKeys(ctx, tx, orgID, name, status, provisionOptions{})
	return d, err
}

// CheckProvision returns the normalized name, or the error Provision would
// return for it whatever the store holds: ErrInvalid for an invalid or
// platform domain, ErrUnavailable when no KeyManager is configured. It
// writes nothing.
func (s *Service) CheckProvision(name string) (string, error) {
	name, err := s.validateName(name)
	if err != nil {
		return "", err
	}
	if s.keys == nil {
		return "", fmt.Errorf("domain: no key manager configured for DKIM keys: %w", model.ErrUnavailable)
	}
	return name, nil
}

// provisionOptions are the optional parts of a new domain.
type provisionOptions struct {
	// id and token are the identifiers a claim or a dispute already gave
	// the customer; empty means generate new ones.
	id    model.DomainID
	token string
	// inherited marks a subdomain that takes its ownership from a verified
	// parent of the organization.
	inherited bool
}

func (s *Service) provisionWithKeys(ctx context.Context, tx ports.Stores, orgID model.OrgID, name string, status model.DomainStatus, opts provisionOptions) (model.Domain, []model.DKIMKey, error) {
	id := opts.id
	if id == "" {
		u, err := s.ids.NewUUID()
		if err != nil {
			return model.Domain{}, nil, fmt.Errorf("domain: new id: %w", err)
		}
		id = model.NewDomainID(u)
	}
	token := opts.token
	if token == "" {
		var err error
		if token, err = s.newToken(); err != nil {
			return model.Domain{}, nil, err
		}
	}
	now := s.clock.Now()
	domain := model.Domain{
		ID:                 id,
		OrgID:              orgID,
		Name:               name,
		Status:             model.DomainPending,
		VerifyToken:        token,
		OwnershipInherited: opts.inherited,
		DKIMSelector:       "c" + now.UTC().Format("200601"),
		DKIMMode:           model.DKIMModeDirect,
		CreatedAt:          now,
	}
	if s.cfg.DelegationEnabled() {
		// New domains delegate: the customer publishes their DKIM CNAMEs
		// once, and rotations never ask for another change.
		domain.DKIMMode, domain.DKIMSelector = model.DKIMModeDelegated, delegatedSlots[0]
	}
	keys, err := s.sealKeys(ctx, domain)
	if err != nil {
		return model.Domain{}, nil, err
	}
	if err := tx.Domains.CreateDomain(ctx, orgID, domain); err != nil {
		return model.Domain{}, nil, fmt.Errorf("domain: create: %w", err)
	}
	for i := range keys {
		if err := tx.Domains.PutDKIMKey(ctx, orgID, keys[i]); err != nil {
			return model.Domain{}, nil, fmt.Errorf("domain: store dkim key: %w", err)
		}
	}
	if status != model.DomainPending {
		if domain, err = tx.Domains.UpdateDomainStatus(ctx, orgID, domain.ID, status, now); err != nil {
			return model.Domain{}, nil, fmt.Errorf("domain: set status: %w", err)
		}
	}
	return domain, keys, nil
}

// newToken returns a fresh ownership token.
func (s *Service) newToken() (string, error) {
	token := make([]byte, verifyTokenBytes)
	if _, err := io.ReadFull(s.random, token); err != nil {
		return "", fmt.Errorf("domain: verify token: %w", err)
	}
	return tokenEncoding.EncodeToString(token), nil
}

func (s *Service) sealKeys(ctx context.Context, d model.Domain) ([]model.DKIMKey, error) {
	keys, err := s.sealKeySet(ctx, d, d.DKIMSelector, d.CreatedAt, model.DKIMKeyActive)
	for i := range keys {
		keys[i].ActivatedAt = d.CreatedAt
	}
	return keys, err
}

// sealKeySet generates a key set (one key per algorithm) with the base
// selector, created at createdAt in status, and seals its private keys.
func (s *Service) sealKeySet(ctx context.Context, domain model.Domain, base string, createdAt time.Time, status model.DKIMKeyStatus) ([]model.DKIMKey, error) {
	pairs, err := s.keyGen()
	if err != nil {
		return nil, fmt.Errorf("domain: dkim keys: %w", err)
	}
	defer func() {
		for i := range pairs {
			clear(pairs[i].PrivateKey)
		}
	}()
	out := make([]model.DKIMKey, 0, len(pairs))
	for _, kp := range pairs {
		selector := selectorFor(base, kp.Algorithm)
		sealed, err := s.keys.Encrypt(ctx, kp.PrivateKey, model.DKIMKeyAAD(domain.OrgID, domain.ID, selector, kp.Algorithm))
		if err != nil {
			return nil, fmt.Errorf("domain: seal dkim key: %w", err)
		}
		out = append(out, model.DKIMKey{
			OrgID: domain.OrgID, DomainID: domain.ID, Selector: selector, Algorithm: kp.Algorithm,
			PublicKey: kp.PublicKey, PrivateKeySealed: sealed, Status: status, CreatedAt: createdAt,
		})
	}
	return out, nil
}

// Get returns one domain. Requires dns:read; a domain-bound principal only
// sees its own domain.
func (s *Service) Get(ctx context.Context, p model.Principal, rawID string) (model.Domain, error) {
	if err := requireScope(p, model.ScopeDNSRead); err != nil {
		return model.Domain{}, err
	}
	d, err := s.getForPrincipal(ctx, p, rawID)
	if errors.Is(err, model.ErrNotFound) {
		if claim, claimErr := s.claimForPrincipal(ctx, p, rawID); claimErr == nil {
			return claimDomain(claim), nil
		}
	}
	return d, err
}

func (s *Service) getForPrincipal(ctx context.Context, p model.Principal, rawID string) (model.Domain, error) {
	id, err := model.ParseDomainID(strings.TrimSpace(rawID))
	if err != nil {
		return model.Domain{}, fmt.Errorf("domain: %w", err)
	}
	if p.DomainID != "" && id != p.DomainID {
		return model.Domain{}, fmt.Errorf("domain: %w", model.ErrNotFound)
	}
	d, err := s.domains.GetDomain(ctx, p.OrgID, id)
	if err != nil {
		return model.Domain{}, fmt.Errorf("domain: get: %w", err)
	}
	return d, nil
}

// List returns the organization's domains, newest first. Requires dns:read; a
// domain-bound principal only sees its own domain.
func (s *Service) List(ctx context.Context, principal model.Principal, page model.PageRequest) (model.Page[model.Domain], error) {
	if err := requireScope(principal, model.ScopeDNSRead); err != nil {
		return model.Page[model.Domain]{}, err
	}
	if principal.DomainID != "" {
		if page.Cursor != "" {
			return model.Page[model.Domain]{}, model.Invalid("page_token", "malformed cursor")
		}
		d, err := s.domains.GetDomain(ctx, principal.OrgID, principal.DomainID)
		if errors.Is(err, model.ErrNotFound) {
			return model.Page[model.Domain]{}, nil
		}
		if err != nil {
			return model.Page[model.Domain]{}, fmt.Errorf("domain: list: %w", err)
		}
		return model.Page[model.Domain]{Items: []model.Domain{d}}, nil
	}
	out, err := s.domains.ListDomains(ctx, principal.OrgID, page)
	if err != nil {
		return model.Page[model.Domain]{}, fmt.Errorf("domain: list: %w", err)
	}
	return out, nil
}

// GetDNSPlan returns the domain and the records to publish. Requires
// dns:read.
func (s *Service) GetDNSPlan(ctx context.Context, principal model.Principal, rawID string) (model.Domain, []model.DNSRecord, error) {
	if err := requireScope(principal, model.ScopeDNSRead); err != nil {
		return model.Domain{}, nil, err
	}
	d, err := s.getForPrincipal(ctx, principal, rawID)
	if errors.Is(err, model.ErrNotFound) {
		if claim, claimErr := s.claimForPrincipal(ctx, principal, rawID); claimErr == nil {
			return claimDomain(claim), []model.DNSRecord{s.cfg.OwnershipRecord(claim.Name, claim.Token)}, nil
		}
	}
	if err != nil {
		return model.Domain{}, nil, err
	}
	return s.planOf(ctx, principal.OrgID, d.ID)
}

func (s *Service) planOf(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.Domain, []model.DNSRecord, error) {
	d, keys, err := s.loadKeys(ctx, orgID, id)
	if err != nil {
		return model.Domain{}, nil, err
	}
	plan, err := s.planFor(ctx, d, keys)
	if err != nil {
		return model.Domain{}, nil, err
	}
	return d, plan, nil
}

// loadKeys reads a domain and its DKIM keys.
func (s *Service) loadKeys(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.Domain, []model.DKIMKey, error) {
	d, err := s.domains.GetDomain(ctx, orgID, id)
	if err != nil {
		return model.Domain{}, nil, fmt.Errorf("domain: get: %w", err)
	}
	keys, err := s.domains.ListDKIMKeys(ctx, orgID, id)
	if err != nil {
		return model.Domain{}, nil, fmt.Errorf("domain: dkim keys: %w", err)
	}
	return d, keys, nil
}

// Verify checks every record of the domain's plan now, stores the results
// and moves the domain between pending, active and degraded_dns. Requires
// dns:write. Verification is naturally idempotent; a non-empty idempotency
// key is only validated.
func (s *Service) Verify(ctx context.Context, principal model.Principal, rawID, idempotencyKey string) (model.Domain, []model.DNSCheck, error) {
	if err := requireScope(principal, model.ScopeDNSWrite); err != nil {
		return model.Domain{}, nil, err
	}
	if idempotencyKey != "" {
		if err := model.ValidateIdempotencyKey(idempotencyKey); err != nil {
			return model.Domain{}, nil, fmt.Errorf("domain: %w", err)
		}
	}
	domain, err := s.getForPrincipal(ctx, principal, rawID)
	if errors.Is(err, model.ErrNotFound) {
		if claim, claimErr := s.claimForPrincipal(ctx, principal, rawID); claimErr == nil {
			return s.verifyClaim(ctx, principal, claim)
		}
	}
	if err != nil {
		return model.Domain{}, nil, err
	}
	if s.resolver == nil {
		return model.Domain{}, nil, fmt.Errorf("domain: no DNS resolver configured: %w", model.ErrUnavailable)
	}
	_, plan, err := s.planOf(ctx, principal.OrgID, domain.ID)
	if err != nil {
		return model.Domain{}, nil, err
	}
	checks, err := s.check(ctx, domain, plan, triggerManual)
	if err != nil {
		return model.Domain{}, nil, err
	}
	var change *model.DomainStatusChange
	err = s.tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		domain, checks, change, err = s.storeVerification(ctx, tx, principal, domain.ID, checks)
		return err
	})
	if err != nil {
		return model.Domain{}, nil, err //nolint:wrapcheck // errors are wrapped inside the transaction
	}
	s.committed(ctx, change, triggerManual)
	return domain, checks, nil
}

// storeVerification commits a verification inside tx: it locks the
// domain, stores checks and applies the transition they call for, and
// audits the verification. When a check whose lookups started later
// committed first, it keeps and returns that result instead.
func (s *Service) storeVerification(ctx context.Context, tx ports.Stores, principal model.Principal, id model.DomainID, checks []model.DNSCheck) (
	model.Domain, []model.DNSCheck, *model.DomainStatusChange, error,
) {
	domain, err := current(ctx, tx, principal.OrgID, id) // locks the domain first
	if err != nil {
		return model.Domain{}, nil, nil, err
	}
	stored, stale, err := superseded(ctx, tx, domain, checks)
	if err != nil {
		return model.Domain{}, nil, nil, err
	}
	var change *model.DomainStatusChange
	if stale {
		checks = stored
	} else {
		if err := tx.Domains.PutDNSChecks(ctx, principal.OrgID, id, checks); err != nil {
			return model.Domain{}, nil, nil, fmt.Errorf("domain: store checks: %w", err)
		}
		domain, change, err = s.apply(ctx, tx, domain, checks, func(ctx context.Context, e audit.Entry) error {
			_, err := s.audit.Record(ctx, tx.Audit, principal, e)
			return err //nolint:wrapcheck // audit errors are already wrapped
		})
		if err != nil {
			return model.Domain{}, nil, nil, err
		}
		if err := s.syncCertificates(ctx, tx, domain, checks); err != nil {
			return model.Domain{}, nil, nil, err
		}
	}
	if _, err := s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionVerify}); err != nil {
		return model.Domain{}, nil, nil, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return domain, checks, change, nil
}

func requireScope(p model.Principal, scope model.Scope) error {
	if p.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !p.HasScope(scope) {
		return model.ErrPermissionDenied
	}
	return nil
}
