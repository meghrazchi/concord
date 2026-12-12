// Package credential is the credential use case: it creates, lists and
// revokes API, SMTP and MCP keys and authenticates presented keys into
// principals (it implements rpc.Authenticator).
//
// Secrets are never stored: only their Argon2id hash (PHC string, OWASP
// parameters m=19456 KiB, t=2, p=1). Authentication costs the same for
// unknown key ids (a dummy hash is verified) as for known ones, compares in
// constant time, and caches successful results for a short TTL in a bounded
// in-process cache that Revoke invalidates on every replica (invalidation.go).
package credential

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Idempotency operation names.
const (
	OperationCreate = "credential.create"
)

// Audit actions.
const (
	ActionCreate = "credential.create"
	ActionRevoke = "credential.revoke"
)

// MaxNameLen bounds a credential name in characters.
const MaxNameLen = 100

// Defaults of Config.
const (
	DefaultCacheTTL      = 30 * time.Second
	DefaultDegradedTTL   = 5 * time.Second
	DefaultCacheSize     = 10_000
	DefaultTouchInterval = time.Minute
)

// Config tunes the service. Zero values take the defaults.
type Config struct {
	// Argon2 are the hashing parameters for new secrets (DefaultParams when
	// zero). Stored hashes carry their own parameters.
	Argon2 Params
	// CacheTTL is how long a successful authentication is cached
	// (DefaultCacheTTL when zero; negative disables the cache).
	CacheTTL time.Duration
	// CacheSize bounds the cache (DefaultCacheSize when zero).
	CacheSize int
	// DegradedCacheTTL is how long a cached authentication is still served
	// while this replica cannot receive invalidations from the others
	// (DefaultDegradedTTL when zero; negative serves nothing from the cache
	// until the subscription is back).
	DegradedCacheTTL time.Duration
	// TouchInterval is the minimum time between two LastUsedAt updates of
	// one credential (DefaultTouchInterval when zero).
	TouchInterval time.Duration
}

func (c Config) withDefaults() Config {
	if c.Argon2 == (Params{}) {
		c.Argon2 = DefaultParams
	}
	if c.CacheTTL == 0 {
		c.CacheTTL = DefaultCacheTTL
	}
	if c.DegradedCacheTTL == 0 {
		c.DegradedCacheTTL = DefaultDegradedTTL
	}
	if c.CacheSize <= 0 {
		c.CacheSize = DefaultCacheSize
	}
	if c.TouchInterval <= 0 {
		c.TouchInterval = DefaultTouchInterval
	}
	return c
}

// Deps are the dependencies of Service.
type Deps struct {
	// Credentials stores credentials (reads outside transactions).
	Credentials ports.CredentialStore
	// Organizations tells whether a credential's organization may be used:
	// a suspended organization or one with a pending deletion
	// authenticates nothing.
	Organizations ports.OrganizationStore
	// Domains resolves domain bindings and allowed_from domains.
	Domains ports.DomainStore
	// Idempotency reserves idempotency keys of CreateCredential.
	Idempotency ports.IdempotencyStore
	// Tx runs writes atomically with their audit events.
	Tx ports.Transactor
	// Keys seals the new secret for idempotent replays of Create. Optional:
	// without it a replay reports ALREADY_EXISTS instead of the secret.
	Keys ports.KeyManager
	// IDs generates credential IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Invalidations carries cache invalidations between core replicas. Optional:
	// without it only this replica's cache is invalidated (single replica,
	// tests); other replicas then rely on the cache TTL.
	Invalidations ports.CredentialInvalidationBus
	// Meter records the invalidation metrics; nil records nothing.
	Meter metric.Meter
	// Audit records create and revoke events.
	Audit *audit.Recorder
	// Logger receives operational warnings (never secrets).
	Logger *slog.Logger
	// Config tunes hashing, caching and touching.
	Config Config
}

// Service is the credential use case. It is safe for concurrent use.
type Service struct {
	creds   ports.CredentialStore
	orgs    ports.OrganizationStore
	domains ports.DomainStore
	tx      ports.Transactor
	keys    ports.KeyManager
	ids     ports.IDGenerator
	clock   ports.Clock
	audit   *audit.Recorder
	log     *slog.Logger
	once    audit.Idempotent
	h       hasher
	dummy   string
	cache   *cache
	touches *toucher
	random  io.Reader
	// cacheMAC keys the cache lookups of presented secrets, so no plain
	// digest of a secret is held in memory.
	cacheMAC []byte
	bus      ports.CredentialInvalidationBus
	inval    invalidationState
}

// New returns the credential service. It computes the dummy hash used to
// equalize the cost of unknown key ids.
func New(deps Deps) (*Service, error) {
	return newService(deps, rand.Reader)
}

// newService is New with the source of randomness (the dummy secret and the
// cache key) injected, so the failure of either can be tested.
func newService(deps Deps, random io.Reader) (*Service, error) {
	if deps.Credentials == nil || deps.Organizations == nil || deps.Domains == nil || deps.Idempotency == nil || deps.Tx == nil ||
		deps.IDs == nil || deps.Clock == nil || deps.Audit == nil || deps.Logger == nil {
		return nil, errors.New("credential: Credentials, Organizations, Domains, Idempotency, Tx, IDs, Clock, Audit and Logger are required")
	}
	cfg := deps.Config.withDefaults()
	service := &Service{
		creds:   deps.Credentials,
		orgs:    deps.Organizations,
		domains: deps.Domains,
		tx:      deps.Tx,
		keys:    deps.Keys,
		ids:     deps.IDs,
		clock:   deps.Clock,
		audit:   deps.Audit,
		log:     deps.Logger,
		once:    audit.Idempotent{Store: deps.Idempotency, Tx: deps.Tx, Clock: deps.Clock},
		h:       argonHasher{params: cfg.Argon2, rand: rand.Reader},
		cache:   newCache(cfg.CacheTTL, cfg.DegradedCacheTTL, cfg.CacheSize),
		touches: newToucher(cfg.TouchInterval, cfg.CacheSize),
		random:  random,
		bus:     deps.Invalidations,
	}
	var err error
	if service.cacheMAC, err = newCacheMAC(service.random); err != nil {
		return nil, err
	}
	if err := service.initInvalidation(deps.Meter); err != nil {
		return nil, err
	}
	var dummy [authn.SecretBytes]byte
	if _, err := io.ReadFull(service.random, dummy[:]); err != nil {
		return nil, fmt.Errorf("credential: dummy secret: %w", err)
	}
	if service.dummy, err = service.h.hash(dummy[:]); err != nil {
		return nil, err
	}
	return service, nil
}

// Authenticate implements rpc.Authenticator: it resolves a full key
// ("concord_<kind>_<keyid>_<secret>") into the principal of its credential.
// Malformed, unknown, revoked and wrong keys are all model.ErrUnauthenticated.
func (s *Service) Authenticate(ctx context.Context, secret string) (model.Principal, error) {
	key, err := authn.Parse(secret)
	if err != nil {
		return model.Principal{}, model.ErrUnauthenticated
	}
	now := s.clock.Now()
	cacheKey := s.cacheKey(secret)
	if p, ok := s.cache.get(cacheKey, now); ok {
		s.touch(ctx, p.OrgID, p.CredentialID, now)
		return p, nil
	}
	gen := s.cache.generation()
	cred, err := s.creds.GetCredentialByKeyID(ctx, key.KeyID())
	if errors.Is(err, model.ErrNotFound) {
		// Equal work for unknown key ids: verify against a dummy hash.
		if _, err := s.h.verify(s.dummy, key.Secret()); err != nil {
			s.log.ErrorContext(ctx, "dummy credential hash is malformed")
		}
		return model.Principal{}, model.ErrUnauthenticated
	}
	if err != nil {
		s.log.WarnContext(ctx, "credential lookup failed", "key_id", key.KeyID(), "error", err)
		return model.Principal{}, fmt.Errorf("credential: lookup: %w", model.ErrUnavailable)
	}
	match, err := s.h.verify(cred.SecretHash, key.Secret())
	if err != nil {
		s.log.ErrorContext(ctx, "stored credential hash is malformed", "credential_id", string(cred.ID))
		return model.Principal{}, model.ErrUnauthenticated
	}
	if !match || cred.Revoked() || string(cred.Kind) != string(key.Kind()) {
		return model.Principal{}, model.ErrUnauthenticated
	}
	if err := s.requireUsableOrganization(ctx, cred.OrgID); err != nil {
		return model.Principal{}, err
	}
	p := cred.Principal()
	s.cache.put(cacheKey, p, now, gen)
	s.touch(ctx, cred.OrgID, cred.ID, now)
	return p, nil
}

// requireUsableOrganization refuses a credential of an organization that is
// suspended or has a pending deletion with ErrUnauthenticated, like any
// other key that does not work. It runs after the secret verified, so the
// answer tells nothing to someone who does not hold the key. The result is
// cached with the principal; InvalidateOrg evicts it when the organization
// is locked.
func (s *Service) requireUsableOrganization(ctx context.Context, orgID model.OrgID) error {
	org, err := s.orgs.GetOrganization(ctx, orgID)
	if errors.Is(err, model.ErrNotFound) {
		return model.ErrUnauthenticated
	}
	if err != nil {
		s.log.WarnContext(ctx, "organization lookup failed", "org_id", string(orgID), "error", err)
		return fmt.Errorf("credential: organization: %w", model.ErrUnavailable)
	}
	if org.Locked() {
		return model.ErrUnauthenticated
	}
	return nil
}

func (s *Service) touch(ctx context.Context, orgID model.OrgID, id model.CredentialID, now time.Time) {
	if !s.touches.due(id, now) {
		return
	}
	if err := s.creds.TouchCredential(ctx, orgID, id, now); err != nil {
		s.log.WarnContext(ctx, "credential touch failed", "credential_id", string(id), "error", err)
	}
}

// CreateInput describes a credential to create.
type CreateInput struct {
	// Name is a 1-100 character label.
	Name string
	// Kind is the key kind.
	Kind model.CredentialKind
	// Scopes must be a subset of the caller's scopes.
	Scopes []string
	// DomainID optionally binds the key to a domain of the organization.
	DomainID string
	// AllowedFrom optionally restricts the sender address.
	AllowedFrom string
	// IdempotencyKey makes retries return the same key (optional).
	IdempotencyKey string
}

// Created is a new credential with its full key, shown once.
type Created struct {
	// Credential is the stored credential.
	Credential model.Credential
	// Secret is the full key "concord_<kind>_<keyid>_<secret>".
	Secret string
}

// errSecretGone is returned when a Create is replayed but the secret was not
// sealed for replay.
var errSecretGone = &model.RejectionError{
	Reason:  reason.AlreadyExists,
	Message: "this idempotency key already created a credential whose secret cannot be shown again; revoke it and create a new one",
}

// Create creates a credential for the caller's organization. Only principals
// with credential:write may create keys, and never with more power than they
// hold themselves: scopes must be a subset of the caller's, and a caller bound
// to a domain or sender address passes the binding on.
func (s *Service) Create(ctx context.Context, principal model.Principal, in CreateInput) (Created, error) {
	if err := requireScope(principal, model.ScopeCredentialWrite); err != nil {
		return Created{}, err
	}
	spec, err := s.validateCreate(ctx, principal, in)
	if err != nil {
		return Created{}, err
	}
	// The caller's credential is part of the hash, so a replay (which returns
	// the secret) only ever goes to the credential that created the key.
	hash := audit.RequestHash(append([]string{string(principal.CredentialID), spec.name, string(spec.kind), string(spec.domainID), spec.allowedFrom}, scopeStrings(spec.scopes)...)...)
	var created Created
	out, err := s.once.Run(ctx, principal.OrgID, OperationCreate, in.IdempotencyKey, hash,
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			cred, key, err := s.issueFromSpec(ctx, tx, principal.OrgID, spec, nil)
			if err != nil {
				return "", nil, err
			}
			if _, err := s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionCreate}); err != nil {
				return "", nil, err //nolint:wrapcheck // audit errors are already wrapped
			}
			created = Created{Credential: cred, Secret: key.Reveal()}
			var sealed []byte
			if s.keys != nil && in.IdempotencyKey != "" {
				if sealed, err = s.keys.Encrypt(ctx, []byte(created.Secret), replayAAD(principal.OrgID, cred.ID)); err != nil {
					return "", nil, fmt.Errorf("credential: seal for replay: %w", err)
				}
			}
			return string(cred.ID), sealed, nil
		})
	if err != nil {
		return Created{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if !out.Replayed {
		return created, nil
	}
	return s.replay(ctx, principal.OrgID, out)
}

func (s *Service) replay(ctx context.Context, orgID model.OrgID, out audit.Outcome) (Created, error) {
	id := model.CredentialID(out.ResourceID)
	cred, err := s.creds.GetCredential(ctx, orgID, id)
	if err != nil {
		return Created{}, fmt.Errorf("credential: replay: %w", err)
	}
	if s.keys == nil || len(out.Response) == 0 {
		return Created{}, errSecretGone
	}
	secret, err := s.keys.Decrypt(ctx, out.Response, replayAAD(orgID, id))
	if err != nil {
		return Created{}, fmt.Errorf("credential: open replay: %w", err)
	}
	return Created{Credential: cred, Secret: string(secret)}, nil
}

func replayAAD(orgID model.OrgID, id model.CredentialID) []byte {
	return []byte("credential.create|" + string(orgID) + "|" + string(id))
}

type createSpec struct {
	name        string
	kind        model.CredentialKind
	scopes      []model.Scope
	domainID    model.DomainID
	allowedFrom string
}

func (s *Service) validateCreate(ctx context.Context, principal model.Principal, in CreateInput) (createSpec, error) {
	name, err := validateName(in.Name)
	if err != nil {
		return createSpec{}, err
	}
	if !in.Kind.Valid() {
		return createSpec{}, model.Invalid("kind", "must be live, test, smtp or mcp")
	}
	if principal.Kind == model.CredentialTest && in.Kind != model.CredentialTest {
		return createSpec{}, fmt.Errorf("a sandbox key may only create sandbox keys: %w", model.ErrPermissionDenied)
	}
	scopes, err := model.ParseScopes(in.Scopes)
	if err != nil {
		return createSpec{}, fmt.Errorf("credential: %w", err)
	}
	if err := checkScopes(principal, in.Kind, scopes); err != nil {
		return createSpec{}, err
	}
	domainID, domainName, err := s.resolveBinding(ctx, principal, in.DomainID)
	if err != nil {
		return createSpec{}, err
	}
	allowedFrom, err := s.resolveAllowedFrom(ctx, principal, in.AllowedFrom, domainName)
	if err != nil {
		return createSpec{}, err
	}
	return createSpec{name: name, kind: in.Kind, scopes: scopes, domainID: domainID, allowedFrom: allowedFrom}, nil
}

func validateName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > MaxNameLen {
		return "", model.Invalid("name", "must be 1-100 characters")
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return "", model.Invalid("name", "must not contain control characters")
	}
	return name, nil
}

var smtpScopes = []model.Scope{model.ScopeSendTx, model.ScopeSendMkt}

func checkScopes(p model.Principal, kind model.CredentialKind, scopes []model.Scope) error {
	if len(scopes) == 0 {
		return model.Invalid("scopes", "at least one scope is required")
	}
	for _, sc := range scopes {
		if !p.HasScope(sc) {
			return fmt.Errorf("scope %s exceeds the caller's scopes: %w", sc, model.ErrPermissionDenied)
		}
	}
	switch kind {
	case model.CredentialSMTP:
		for _, sc := range scopes {
			if !slices.Contains(smtpScopes, sc) {
				return model.Invalid("scopes", "smtp keys may only hold send:tx and send:mkt")
			}
		}
	case model.CredentialMCP:
		if slices.Contains(scopes, model.ScopeCredentialWrite) {
			return model.Invalid("scopes", "mcp keys may not hold credential:write")
		}
	default:
	}
	return nil
}

// resolveBinding returns the domain binding of the new key and the bound
// domain's name.
func (s *Service) resolveBinding(ctx context.Context, principal model.Principal, raw string) (model.DomainID, string, error) {
	id := model.DomainID(strings.TrimSpace(raw))
	if id == "" {
		id = principal.DomainID // a bound caller passes its binding on
	}
	if principal.DomainID != "" && id != principal.DomainID {
		return "", "", fmt.Errorf("a domain-bound key may only create keys bound to its domain: %w", model.ErrPermissionDenied)
	}
	if id == "" {
		return "", "", nil
	}
	if _, err := model.ParseDomainID(string(id)); err != nil {
		return "", "", fmt.Errorf("credential: %w", err)
	}
	d, err := s.domains.GetDomain(ctx, principal.OrgID, id)
	if err != nil {
		return "", "", fmt.Errorf("credential: domain_id: %w", err)
	}
	return id, d.Name, nil
}

func (s *Service) resolveAllowedFrom(ctx context.Context, principal model.Principal, raw, boundDomain string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return principal.AllowedFrom, nil // a restricted caller passes its restriction on
	}
	addr, err := model.NormalizeEmail(raw)
	if err != nil {
		return "", model.Invalid("allowed_from", "must be a bare e-mail address")
	}
	if principal.AllowedFrom != "" {
		if !strings.EqualFold(addr, principal.AllowedFrom) {
			return "", fmt.Errorf("a sender-restricted key may only create keys with the same restriction: %w", model.ErrPermissionDenied)
		}
		return principal.AllowedFrom, nil
	}
	domain := model.EmailDomain(addr)
	if boundDomain != "" {
		if domain != boundDomain {
			return "", model.Invalid("allowed_from", "must be an address on the bound domain")
		}
		return addr, nil
	}
	if _, err := s.domains.GetDomainByName(ctx, principal.OrgID, domain); err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return "", model.Invalid("allowed_from", "must be an address on a domain of the organization")
		}
		return "", fmt.Errorf("credential: allowed_from domain: %w", err)
	}
	return addr, nil
}

// IssueInput describes a credential issued by the platform (bootstrap).
type IssueInput struct {
	// Name is a 1-100 character label.
	Name string
	// Kind is the key kind.
	Kind model.CredentialKind
	// Scopes are granted as is.
	Scopes []model.Scope
	// Key, when set, is used instead of a generated key (dev seed only).
	Key *authn.Key
}

// Issue creates a credential for orgID through tx without principal checks.
// It is a platform operation (concord-core bootstrap, the dev seed); never
// reach it with a tenant's request. The audit actor is the system.
func (s *Service) Issue(ctx context.Context, tx ports.Stores, orgID model.OrgID, in IssueInput) (model.Credential, authn.Key, error) {
	name, err := validateName(in.Name)
	if err != nil {
		return model.Credential{}, authn.Key{}, err
	}
	if !in.Kind.Valid() {
		return model.Credential{}, authn.Key{}, model.Invalid("kind", "must be live, test, smtp or mcp")
	}
	if in.Key != nil && string(in.Key.Kind()) != string(in.Kind) {
		return model.Credential{}, authn.Key{}, model.Invalid("key", "kind does not match")
	}
	cred, key, err := s.issueFromSpec(ctx, tx, orgID, createSpec{name: name, kind: in.Kind, scopes: slices.Clone(in.Scopes)}, in.Key)
	if err != nil {
		return model.Credential{}, authn.Key{}, err
	}
	if _, err := s.audit.RecordSystem(ctx, tx.Audit, orgID, audit.Entry{Action: ActionCreate}); err != nil {
		return model.Credential{}, authn.Key{}, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return cred, key, nil
}

func (s *Service) issueFromSpec(ctx context.Context, tx ports.Stores, orgID model.OrgID, spec createSpec, preset *authn.Key) (model.Credential, authn.Key, error) {
	var key authn.Key
	if preset != nil {
		key = *preset
	} else {
		var err error
		if key, err = authn.Generate(authn.Kind(spec.kind)); err != nil {
			return model.Credential{}, authn.Key{}, fmt.Errorf("credential: generate key: %w", err)
		}
	}
	hash, err := s.h.hash(key.Secret())
	if err != nil {
		return model.Credential{}, authn.Key{}, err
	}
	u, err := s.ids.NewUUID()
	if err != nil {
		return model.Credential{}, authn.Key{}, fmt.Errorf("credential: new id: %w", err)
	}
	cred := model.Credential{
		ID:          model.NewCredentialID(u),
		OrgID:       orgID,
		Name:        spec.name,
		Kind:        spec.kind,
		KeyID:       key.KeyID(),
		SecretHash:  hash,
		Scopes:      spec.scopes,
		DomainID:    spec.domainID,
		AllowedFrom: spec.allowedFrom,
		CreatedAt:   s.clock.Now(),
	}
	if err := tx.Credentials.CreateCredential(ctx, orgID, cred); err != nil {
		return model.Credential{}, authn.Key{}, fmt.Errorf("credential: create: %w", err)
	}
	return cred, key, nil
}

// Revoke revokes a credential of the caller's organization. A caller cannot
// revoke a key that is more powerful than itself (more scopes, or outside its
// domain binding, which is reported as not found). Revoking a revoked key
// returns it unchanged. The authentication cache of this replica is
// invalidated at once and the others are told through the invalidation bus
// (see invalidation.go for the latency when they cannot be reached).
func (s *Service) Revoke(ctx context.Context, principal model.Principal, rawID, idempotencyKey string) (model.Credential, error) {
	if err := requireScope(principal, model.ScopeCredentialWrite); err != nil {
		return model.Credential{}, err
	}
	id, err := model.ParseCredentialID(rawID)
	if err != nil {
		return model.Credential{}, fmt.Errorf("credential: %w", err)
	}
	if idempotencyKey != "" {
		if err := model.ValidateIdempotencyKey(idempotencyKey); err != nil {
			return model.Credential{}, fmt.Errorf("credential: %w", err)
		}
	}
	target, err := s.creds.GetCredential(ctx, principal.OrgID, id)
	if err != nil {
		return model.Credential{}, fmt.Errorf("credential: revoke: %w", err)
	}
	if principal.DomainID != "" && target.DomainID != principal.DomainID {
		return model.Credential{}, fmt.Errorf("credential: revoke: %w", model.ErrNotFound)
	}
	if !principal.HasAllScopes(target.Scopes...) {
		return model.Credential{}, fmt.Errorf("the credential holds scopes the caller lacks: %w", model.ErrPermissionDenied)
	}
	var revoked model.Credential
	err = s.tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if revoked, err = tx.Credentials.RevokeCredential(ctx, principal.OrgID, id, s.clock.Now()); err != nil {
			return fmt.Errorf("credential: revoke: %w", err)
		}
		if _, err := s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionRevoke}); err != nil {
			return err //nolint:wrapcheck // audit errors are already wrapped
		}
		return nil
	})
	if err != nil {
		return model.Credential{}, err //nolint:wrapcheck // errors are wrapped inside the transaction
	}
	s.InvalidateCredential(ctx, principal.OrgID, id)
	return revoked, nil
}

// List returns the organization's credentials, newest first. A domain-bound
// caller only sees keys bound to its domain.
func (s *Service) List(ctx context.Context, p model.Principal, includeRevoked bool, page model.PageRequest) (model.Page[model.Credential], error) {
	if err := requireScope(p, model.ScopeCredentialWrite); err != nil {
		return model.Page[model.Credential]{}, err
	}
	out, err := s.creds.ListCredentials(ctx, p.OrgID, includeRevoked, page)
	if err != nil {
		return model.Page[model.Credential]{}, fmt.Errorf("credential: list: %w", err)
	}
	if p.DomainID != "" {
		out.Items = slices.DeleteFunc(out.Items, func(c model.Credential) bool { return c.DomainID != p.DomainID })
	}
	return out, nil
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

func scopeStrings(scopes []model.Scope) []string {
	out := make([]string, len(scopes))
	for i, s := range scopes {
		out[i] = string(s)
	}
	return out
}
