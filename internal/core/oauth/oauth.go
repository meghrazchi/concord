// Package oauth is the OAuth 2.1 authorization server of the Mail Core
// (docs/MCP_AND_TOOLS.md §6, ADR-014): RFC 7591 dynamic client registration
// for public clients, the authorization code flow with mandatory PKCE S256
// and consent through a console session, RFC 8707 audience-bound opaque
// access tokens, refresh token rotation with reuse detection, RFC 7009
// revocation, and the consent list users manage in the console.
//
// All state lives in the OAuthStore (PostgreSQL in production), so every
// HTTP adapter replica is stateless; single-use codes and refresh rotation
// are enforced atomically by the store. Tokens and codes are 256-bit random
// strings of which only the SHA-256 is stored. Every failure maps to an
// RFC 6749 error code (RejectionError metadata "oauth_error"), and whether
// the adapter may redirect it to the client ("redirect").
package oauth

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// RFC 6749, 7591 and 8707 error codes (the "oauth_error" metadata).
const (
	ErrInvalidRequest          = "invalid_request"
	ErrInvalidClient           = "invalid_client"
	ErrInvalidGrant            = "invalid_grant"
	ErrUnauthorizedClient      = "unauthorized_client"
	ErrUnsupportedGrantType    = "unsupported_grant_type"
	ErrInvalidScope            = "invalid_scope"
	ErrAccessDenied            = "access_denied"
	ErrUnsupportedResponseType = "unsupported_response_type"
	ErrInvalidTarget           = "invalid_target"
	ErrInvalidRedirectURI      = "invalid_redirect_uri"
	ErrInvalidClientMetadata   = "invalid_client_metadata"
	ErrTemporarilyUnavailable  = "temporarily_unavailable"
)

// Metadata keys of the RejectionError.
const (
	// MetaError carries the RFC 6749 error code.
	MetaError = "oauth_error"
	// MetaRedirect is "true" when the adapter may send the error to the
	// client's redirect URI (the client and redirect URI were verified).
	MetaRedirect = "redirect"
	// MetaRedirectURI is the verified redirect URI a redirectable refusal
	// goes to. The adapter redirects there and never to the redirect_uri
	// of the request it received.
	MetaRedirectURI = "redirect_uri"
)

// Grant types.
const (
	GrantAuthorizationCode = "authorization_code"
	GrantRefreshToken      = "refresh_token"
)

// Audit actions (organization audit log) and identity trail actions.
const (
	ActionClientRegister = "oauth.client_register"
	ActionConsentGrant   = "oauth.consent_grant"
	ActionConsentRevoke  = "oauth.consent_revoke"
	ActionTokenIssue     = "oauth.token_issue"   //nolint:gosec // G101: an audit action name, not a credential
	ActionTokenRefresh   = "oauth.token_refresh" //nolint:gosec // G101: an audit action name, not a credential
	ActionTokenRevoke    = "oauth.token_revoke"  //nolint:gosec // G101: an audit action name, not a credential
	ActionRefreshReuse   = "oauth.refresh_reuse"
	ActionCodeReuse      = "oauth.code_reuse"
	ActionExchangeFailed = "oauth.exchange_failed"
)

// oauthError is a refusal with an RFC 6749 error code.
func oauthError(code, desc string, redirect bool) error {
	reasonCode := reason.InvalidArgument
	switch code {
	case ErrInvalidClient:
		reasonCode = reason.Unauthenticated
	case ErrAccessDenied, ErrUnauthorizedClient:
		reasonCode = reason.UnauthorizedScope
	case ErrTemporarilyUnavailable:
		reasonCode = reason.Unavailable
	default:
	}
	return &model.RejectionError{
		Reason: reasonCode, Message: desc,
		Metadata: map[string]string{MetaError: code, MetaRedirect: strconv.FormatBool(redirect)},
	}
}

// withRedirectURI adds the verified redirect URI to err when it is a
// redirectable OAuth refusal; every method that verified the URI defers it.
func withRedirectURI(err error, redirectURI string) error {
	var rej *model.RejectionError
	if err == nil || !errors.As(err, &rej) || rej.Metadata[MetaRedirect] != "true" {
		return err
	}
	metadata := maps.Clone(rej.Metadata)
	metadata[MetaRedirectURI] = redirectURI
	return &model.RejectionError{Reason: rej.Reason, Message: rej.Message, Metadata: metadata}
}

func invalidRedirect(desc string) error {
	return oauthError(ErrInvalidRedirectURI, "redirect_uri "+desc, false)
}

// Code returns the RFC 6749 error code of err and whether it may be
// redirected to the client; ok is false for errors that are not OAuth
// refusals (unavailable store, rate limits).
func Code(err error) (code string, redirect, ok bool) {
	var rej *model.RejectionError
	if !errors.As(err, &rej) || rej.Metadata[MetaError] == "" {
		return "", false, false
	}
	return rej.Metadata[MetaError], rej.Metadata[MetaRedirect] == "true", true
}

// Defaults of Config.
const (
	DefaultCodeTTL    = 60 * time.Second
	DefaultAccessTTL  = time.Hour
	DefaultRefreshTTL = 30 * 24 * time.Hour
	DefaultGrantTTL   = 90 * 24 * time.Hour
	DefaultCacheTTL   = 30 * time.Second
	DefaultCacheSize  = 10_000
	// DefaultDegradedCacheTTL is how long a cached token is still served
	// while this replica cannot receive invalidations.
	DefaultDegradedCacheTTL = 5 * time.Second
	DefaultUnusedClientTTL  = 24 * time.Hour
	DefaultIdleClientTTL    = 90 * 24 * time.Hour
	DefaultRetention        = 24 * time.Hour
	DefaultPurgeInterval    = time.Hour
	DefaultPurgeBatch       = 1000
	// MaxCodeTTL is the longest an authorization code may live.
	MaxCodeTTL = 60 * time.Second
)

// Config tunes lifetimes, caching and the purge job. Zero values take the
// defaults; Resources is required.
type Config struct {
	// Resources are the protected resources tokens may be issued for
	// (CONCORD_OAUTH_RESOURCES), for example
	// "https://mcp.concord.example/mcp". Compared in canonical form.
	Resources []string
	// CodeTTL is the lifetime of an authorization code (at most 60 s).
	CodeTTL time.Duration
	// AccessTTL is the lifetime of an access token (default 1 h).
	AccessTTL time.Duration
	// RefreshTTL is how long a refresh token stays usable (default 30
	// days); every rotation starts a new period, never past the grant.
	RefreshTTL time.Duration
	// GrantTTL bounds a grant and every token of it (default 90 days).
	GrantTTL time.Duration
	// CacheTTL is how long an authenticated access token is reused in
	// process (default 30 s; negative disables the cache).
	CacheTTL time.Duration
	// CacheSize bounds the cache (default 10,000 tokens).
	CacheSize int
	// DegradedCacheTTL is how long after it was cached a token is still
	// served while this replica's invalidation subscription is down
	// (default 5 s; negative serves nothing from the cache then). It has no
	// effect without an invalidation bus.
	DegradedCacheTTL time.Duration
	// UnusedClientTTL purges clients that never obtained a token (default
	// 24 h after registration).
	UnusedClientTTL time.Duration
	// IdleClientTTL purges clients not used for this long, with their
	// grants (default 90 days).
	IdleClientTTL time.Duration
	// Retention keeps expired codes, tokens and dead grants this long, so a
	// replay is still recognized (default 24 h).
	Retention time.Duration
	// PurgeInterval is the purge job's wait between passes (default 1 h).
	PurgeInterval time.Duration
	// PurgeBatch bounds the rows of each kind one pass deletes (default
	// 1000).
	PurgeBatch int
}

// WithDefaults returns c with every zero field set to its default.
func (c Config) WithDefaults() Config {
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&c.CodeTTL, DefaultCodeTTL)
	def(&c.AccessTTL, DefaultAccessTTL)
	def(&c.RefreshTTL, DefaultRefreshTTL)
	def(&c.GrantTTL, DefaultGrantTTL)
	def(&c.CacheTTL, DefaultCacheTTL)
	def(&c.DegradedCacheTTL, DefaultDegradedCacheTTL)
	def(&c.UnusedClientTTL, DefaultUnusedClientTTL)
	def(&c.IdleClientTTL, DefaultIdleClientTTL)
	def(&c.Retention, DefaultRetention)
	def(&c.PurgeInterval, DefaultPurgeInterval)
	if c.CacheSize <= 0 {
		c.CacheSize = DefaultCacheSize
	}
	if c.PurgeBatch <= 0 {
		c.PurgeBatch = DefaultPurgeBatch
	}
	return c
}

// Validate checks a configuration with defaults applied.
func (c Config) Validate() error {
	var errs []error
	if len(c.Resources) == 0 {
		errs = append(errs, errors.New("at least one resource is required"))
	}
	for _, r := range c.Resources {
		if _, ok := CanonicalResource(r); !ok {
			errs = append(errs, fmt.Errorf("resource %q must be an absolute http(s) URI without query or fragment", r))
		}
	}
	if c.CodeTTL < time.Second || c.CodeTTL > MaxCodeTTL {
		errs = append(errs, errors.New("the code lifetime must be between 1 s and 60 s"))
	}
	positive := map[string]time.Duration{
		"access token lifetime": c.AccessTTL, "refresh token lifetime": c.RefreshTTL, "grant lifetime": c.GrantTTL,
		"unused client lifetime": c.UnusedClientTTL, "idle client lifetime": c.IdleClientTTL,
		"retention": c.Retention, "purge interval": c.PurgeInterval,
	}
	for name, d := range positive {
		if d <= 0 {
			errs = append(errs, fmt.Errorf("the %s must be positive", name))
		}
	}
	if c.AccessTTL > c.GrantTTL || c.RefreshTTL > c.GrantTTL {
		errs = append(errs, errors.New("token lifetimes must not exceed the grant lifetime"))
	}
	return errors.Join(errs...)
}

// Sessions resolves console session tokens (implemented by
// *identity.Service).
type Sessions interface {
	// Authenticate returns the live session of token and its user.
	Authenticate(ctx context.Context, token string) (identity.Current, error)
	// Admit applies the organization's sign-in rules (second factor, single
	// sign-on, IP allowlist) to the session acting for member.
	Admit(ctx context.Context, cur identity.Current, member model.Membership) error
}

// Deps are the service's dependencies.
type Deps struct {
	// Store holds clients, grants, codes and tokens.
	Store ports.OAuthStore
	// Members reads memberships and appends to the identity trail.
	Members ports.IdentityStore
	// Sessions authenticates the consenting user's console session.
	Sessions Sessions
	// Organizations tells whether an organization may be used: the grants
	// of a suspended organization, or one with a pending deletion, issue
	// and authenticate no tokens.
	Organizations ports.OrganizationStore
	// Tx writes organization audit events and reads organization names.
	Tx ports.Transactor
	// Audit builds organization audit events.
	Audit *audit.Recorder
	// Limiter enforces registration, authorization and token limits.
	Limiter ports.RateLimiter
	// IDs generates IDs.
	IDs ports.IDGenerator
	// Clock reads time.
	Clock ports.Clock
	// Logger receives operational logs (never tokens, codes or verifiers).
	Logger *slog.Logger
	// Invalidations carries access token cache invalidations between the
	// core replicas; nil keeps the cache coherent within this process only
	// (other replicas rely on the cache TTL).
	Invalidations ports.OAuthInvalidationBus
	// Meter records the OAuth metrics; nil records nothing.
	Meter metric.Meter
	// Rand is the randomness source of tokens (default crypto/rand).
	Rand io.Reader
}

// Service is the authorization server use case. It is safe for concurrent
// use and holds no state but a bounded cache of authenticated access
// tokens.
type Service struct {
	d         Deps
	cfg       Config
	resources []string
	cache     *cache
	events    metric.Int64Counter
	// cacheMAC keys the cache lookups of presented tokens, so no plain
	// digest of a token is held in memory.
	cacheMAC []byte
	bus      ports.OAuthInvalidationBus
	inval    invalidationState
}

// New returns a Service.
func New(deps Deps, cfg Config) (*Service, error) {
	if deps.Store == nil || deps.Members == nil || deps.Sessions == nil || deps.Organizations == nil || deps.Tx == nil || deps.Audit == nil ||
		deps.Limiter == nil || deps.IDs == nil || deps.Clock == nil || deps.Logger == nil {
		return nil, errors.New("oauth: every dependency except Meter and Rand is required")
	}
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("oauth: %w", err)
	}
	if deps.Rand == nil {
		deps.Rand = rand.Reader
	}
	return newService(deps, cfg)
}

// newService builds the Service of validated dependencies and configuration:
// its metrics, the keyed cache and the invalidation state.
func newService(deps Deps, cfg Config) (*Service, error) {
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("oauth")
	}
	events, err := newEventsCounter(meter)
	if err != nil {
		return nil, err
	}
	cacheMAC, err := newCacheMAC(rand.Reader)
	if err != nil {
		return nil, err
	}
	svc := &Service{
		d: deps, cfg: cfg, resources: canonicalResources(cfg.Resources), events: events, cacheMAC: cacheMAC, bus: deps.Invalidations,
		cache: newCache(cfg.CacheTTL, cfg.DegradedCacheTTL, cfg.CacheSize),
	}
	if err := svc.initInvalidation(meter); err != nil {
		return nil, err
	}
	return svc, nil
}

// newEventsCounter registers the event counter on meter.
func newEventsCounter(meter metric.Meter) (metric.Int64Counter, error) {
	events, err := meter.Int64Counter("concord_oauth_events_total",
		metric.WithDescription("OAuth authorization server events by kind (no client or tenant labels)."))
	if err != nil {
		return nil, fmt.Errorf("oauth: metric: %w", err)
	}
	return events, nil
}

// canonicalResources returns the canonical form of each configured resource.
func canonicalResources(configured []string) []string {
	resources := make([]string, 0, len(configured))
	for _, resource := range configured {
		canonical, _ := CanonicalResource(resource)
		resources = append(resources, canonical)
	}
	return resources
}

// Resources returns the canonical protected resources tokens are issued
// for.
func (s *Service) Resources() []string { return append([]string(nil), s.resources...) }

func (s *Service) count(ctx context.Context, event string) {
	s.events.Add(ctx, 1, metric.WithAttributes(attribute.String("event", event)))
}

// Rate limits. Keys hold IDs or client addresses, never secrets.
var (
	limitRegisterIP  = ports.RateLimit{Limit: 20, Window: time.Hour}
	limitAuthorize   = ports.RateLimit{Limit: 60, Window: 15 * time.Minute}
	limitTokenClient = ports.RateLimit{Limit: 120, Window: time.Minute}
	limitTokenIP     = ports.RateLimit{Limit: 300, Window: time.Minute}
	limitRevokeIP    = ports.RateLimit{Limit: 120, Window: time.Minute}
)

// limit consumes one unit of key and turns a refusal into RATE_LIMITED with
// retry_after.
func (s *Service) limit(ctx context.Context, key string, l ports.RateLimit) error {
	d, err := s.d.Limiter.Allow(ctx, "oauth:"+key, l, 1)
	if err != nil {
		return fmt.Errorf("oauth: rate limiter: %w", errors.Join(model.ErrUnavailable, err))
	}
	if d.Allowed {
		return nil
	}
	secs := strconv.Itoa(max(1, int((d.RetryAfter+time.Second-1)/time.Second)))
	return &model.RejectionError{
		Reason:   reason.RateLimited,
		Message:  "too many requests; retry after " + secs + " seconds",
		Metadata: map[string]string{"retry_after": secs},
	}
}

// ipKey is the rate-limit key part of a client address.
func ipKey(c identity.Client) string {
	if c.IP == "" {
		return "unknown"
	}
	return strings.ToLower(c.IP)
}

func (s *Service) newUUID() (model.UUID, error) {
	u, err := s.d.IDs.NewUUID()
	if err != nil {
		return model.NilUUID, fmt.Errorf("oauth: new id: %w", err)
	}
	return u, nil
}

// trail appends an identity trail event; failures are logged.
func (s *Service) trail(ctx context.Context, c identity.Client, user model.UserID, org model.OrgID, action, result string) {
	u, err := s.newUUID()
	if err == nil {
		err = s.d.Members.AppendIdentityEvent(ctx, model.IdentityEvent{
			ID: u, UserID: user, OrgID: org, Action: action, Result: result,
			IP: c.IP, RequestID: c.RequestID, OccurredAt: s.d.Clock.Now(),
		})
	}
	if err != nil {
		s.d.Logger.WarnContext(ctx, "oauth identity trail failed", "action", action, "error", err)
	}
}

// grantPrincipal is the audit actor of a grant's tokens.
func grantPrincipal(g model.OAuthGrant) model.Principal {
	return model.Principal{OrgID: g.OrgID, Kind: model.CredentialMCP, GrantID: g.ID, UserID: g.UserID}
}

// auditGrant appends an organization audit event for the grant's actor.
func (s *Service) auditGrant(ctx context.Context, g model.OAuthGrant, c identity.Client, action, result string) error {
	err := s.d.Tx.InTenantTx(ctx, g.OrgID, func(ctx context.Context, tx ports.Stores) error {
		_, err := s.d.Audit.Record(ctx, tx.Audit, grantPrincipal(g), audit.Entry{Action: action, ResultReason: result, RequestID: c.RequestID})
		return err //nolint:wrapcheck // wrapped below.
	})
	if err != nil {
		return fmt.Errorf("oauth: audit: %w", err)
	}
	return nil
}

// auditUser appends an organization audit event with the user as actor.
func (s *Service) auditUser(ctx context.Context, org model.OrgID, user model.UserID, c identity.Client, action string) error {
	err := s.d.Tx.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		_, err := s.d.Audit.RecordUser(ctx, tx.Audit, org, user, audit.Entry{Action: action, ResultReason: audit.ResultOK, RequestID: c.RequestID})
		return err //nolint:wrapcheck // wrapped below.
	})
	if err != nil {
		return fmt.Errorf("oauth: audit: %w", err)
	}
	return nil
}

// bestEffort logs an audit failure instead of failing the request (token
// events whose request already changed state).
func (s *Service) bestEffort(ctx context.Context, action string, err error) {
	if err != nil {
		s.d.Logger.ErrorContext(ctx, "oauth audit failed", "action", action, "error", err)
	}
}

// RegisterClient registers a public client (RFC 7591), rate limited per
// client address. The registration is recorded in the identity trail.
func (s *Service) RegisterClient(ctx context.Context, caller identity.Client, in Registration) (model.OAuthClient, error) {
	if err := s.limit(ctx, "register:ip:"+ipKey(caller), limitRegisterIP); err != nil {
		return model.OAuthClient{}, err
	}
	name, uris, err := ValidateRegistration(in)
	if err != nil {
		return model.OAuthClient{}, err
	}
	u, err := s.newUUID()
	if err != nil {
		return model.OAuthClient{}, err
	}
	client := model.OAuthClient{ID: model.NewOAuthClientID(u), Name: name, RedirectURIs: uris, CreatedAt: s.d.Clock.Now()}
	if err := s.d.Store.CreateOAuthClient(ctx, client); err != nil {
		return model.OAuthClient{}, fmt.Errorf("oauth: register client: %w", err)
	}
	s.trail(ctx, caller, "", "", ActionClientRegister, audit.ResultOK)
	s.count(ctx, "client_registered")
	return client, nil
}
