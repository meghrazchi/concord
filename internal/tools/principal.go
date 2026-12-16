package tools

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Principal is the authenticated caller as reported by
// CredentialService.Authenticate. Adapters use it for UI decisions (which
// tools to show); the Mail Core re-checks every RPC.
type Principal struct {
	// OrgID is the caller's organization ("org_...").
	OrgID string
	// CredentialID is the credential that authenticated ("key_...").
	CredentialID string
	// Kind is the credential kind (authn.KindLive, KindTest, KindSMTP,
	// KindMCP), or empty when the core reports an unknown kind.
	Kind authn.Kind
	// Scopes are the granted scopes.
	Scopes []string
	// DomainID, when set, binds the credential to one domain.
	DomainID string
	// AllowedFrom, when set, is the only sender address allowed.
	AllowedFrom string
	// GrantID is set instead of CredentialID when an OAuth access token
	// authenticated ("ogr_...").
	GrantID string
	// UserID is the user who consented to the OAuth grant ("usr_..."); for a
	// staff principal, the roster ID of the staff member.
	UserID string
	// StaffRole is the staff role of a staff principal (concord-mcp
	// --role=admin); empty for every customer principal. Its Scopes are the
	// permissions of the role (internal/staff).
	StaffRole string
}

// ActorID identifies what authenticated: the credential ID of a key or
// the grant ID of an OAuth access token (stable across token refresh).
func (p Principal) ActorID() string {
	if p.GrantID != "" {
		return p.GrantID
	}
	return p.CredentialID
}

// HasScope reports whether the principal was granted scope.
func (p Principal) HasScope(scope string) bool { return slices.Contains(p.Scopes, scope) }

// principalFromProto converts the core's Principal.
func principalFromProto(p *corev1.Principal) Principal {
	return Principal{
		OrgID:        p.GetOrgId(),
		CredentialID: p.GetCredentialId(),
		Kind:         kindFromProto(p.GetKind()),
		Scopes:       slices.Clone(p.GetScopes()),
		DomainID:     p.GetDomainId(),
		AllowedFrom:  p.GetAllowedFrom(),
		GrantID:      p.GetGrantId(),
		UserID:       p.GetUserId(),
	}
}

func kindFromProto(k corev1.CredentialKind) authn.Kind {
	switch k {
	case corev1.CredentialKind_CREDENTIAL_KIND_LIVE:
		return authn.KindLive
	case corev1.CredentialKind_CREDENTIAL_KIND_TEST:
		return authn.KindTest
	case corev1.CredentialKind_CREDENTIAL_KIND_SMTP:
		return authn.KindSMTP
	case corev1.CredentialKind_CREDENTIAL_KIND_MCP:
		return authn.KindMCP
	default:
		return ""
	}
}

// Authentication errors returned by Authenticator.Authenticate.
var (
	// ErrUnauthenticated: the key is missing, malformed, unknown or revoked.
	ErrUnauthenticated = errors.New("tools: unauthenticated")
	// ErrAuthUnavailable: the Mail Core could not be asked; retry later.
	ErrAuthUnavailable = errors.New("tools: authentication unavailable")
)

// CredentialAuthenticator is the part of the CredentialService client the
// Authenticator uses.
type CredentialAuthenticator interface {
	// Authenticate resolves the bearer in the request header.
	Authenticate(ctx context.Context, req *connect.Request[corev1.AuthenticateRequest]) (*connect.Response[corev1.AuthenticateResponse], error)
}

// AuthCacheTTL is how long a resolved principal is reused.
const AuthCacheTTL = 30 * time.Second

// maxCacheEntries bounds the cache; when full, expired entries are dropped
// and, if still full, the cache is cleared.
const maxCacheEntries = 10_000

// authCallTimeout bounds one Authenticate RPC.
const authCallTimeout = 5 * time.Second

type cacheEntry struct {
	p       Principal
	expires time.Time
}

// Authenticator resolves bearer keys into principals through the Mail Core and
// caches successful results for AuthCacheTTL, keyed by the SHA-256 of the key
// (the key itself is never stored). Failures are not cached. It is safe for
// concurrent use.
//
// An Authenticator with an audience (NewResourceAuthenticator) also
// accepts OAuth access tokens issued for that protected resource; one
// without refuses them locally.
type Authenticator struct {
	client   CredentialAuthenticator
	clock    clock.Clock
	audience string

	mu      sync.Mutex
	entries map[[sha256.Size]byte]cacheEntry
}

// NewAuthenticator returns an Authenticator. clk defaults to the wall clock.
func NewAuthenticator(client CredentialAuthenticator, clk clock.Clock) *Authenticator {
	if clk == nil {
		clk = clock.Real{}
	}
	return &Authenticator{client: client, clock: clk, entries: map[[sha256.Size]byte]cacheEntry{}}
}

// NewResourceAuthenticator returns an Authenticator for the protected
// resource audience (its canonical URI, for example
// "https://mcp.concord.example/mcp"): it accepts credential keys and OAuth
// access tokens issued for audience.
func NewResourceAuthenticator(client CredentialAuthenticator, clk clock.Clock, audience string) *Authenticator {
	a := NewAuthenticator(client, clk)
	a.audience = audience
	return a
}

// Audience returns the protected resource OAuth tokens must be issued for
// (empty: OAuth tokens are refused). Tool calls carry it to the Mail Core
// in Call.Audience.
func (a *Authenticator) Audience() string { return a.audience }

// wellFormed reports whether bearer is a key, or an access token when the
// Authenticator has an audience.
func (a *Authenticator) wellFormed(bearer string) bool {
	if authn.IsOAuthAccessToken(bearer) {
		return a.audience != "" && authn.ValidBearer(bearer)
	}
	_, err := authn.Parse(bearer)
	return err == nil
}

// Authenticate returns the principal for bearer. The key format is checked
// locally first so garbage never reaches the core. Errors wrap
// ErrUnauthenticated or ErrAuthUnavailable.
func (a *Authenticator) Authenticate(ctx context.Context, bearer string) (Principal, error) {
	if !a.wellFormed(bearer) {
		return Principal{}, ErrUnauthenticated
	}
	key := sha256.Sum256([]byte(bearer))
	now := a.clock.Now()
	a.mu.Lock()
	e, ok := a.entries[key]
	a.mu.Unlock()
	if ok && now.Before(e.expires) {
		return e.p, nil
	}

	ctx, cancel := context.WithTimeout(ctx, authCallTimeout)
	defer cancel()
	req := connect.NewRequest(&corev1.AuthenticateRequest{})
	authn.SetBearerToken(req.Header(), bearer)
	if a.audience != "" {
		req.Header().Set(authn.ResourceHeader, a.audience)
	}
	resp, err := a.client.Authenticate(ctx, req)
	if err != nil {
		if r, _, ok := reason.FromError(err); ok && (r == reason.Unauthenticated || r == reason.UnauthorizedScope) {
			return Principal{}, ErrUnauthenticated
		}
		return Principal{}, fmt.Errorf("%w: %w", ErrAuthUnavailable, err)
	}
	principal := principalFromProto(resp.Msg.GetPrincipal())
	if principal.OrgID == "" || principal.ActorID() == "" {
		return Principal{}, fmt.Errorf("%w: core returned an empty principal", ErrAuthUnavailable)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.entries) >= maxCacheEntries {
		for k := range a.entries {
			if !now.Before(a.entries[k].expires) {
				delete(a.entries, k)
			}
		}
		if len(a.entries) >= maxCacheEntries {
			clear(a.entries)
		}
	}
	a.entries[key] = cacheEntry{p: principal, expires: now.Add(AuthCacheTTL)}
	return principal, nil
}

// KindAllowed reports whether kind is one of allowed (case-sensitive). An
// empty allowed list allows every kind.
func KindAllowed(kind authn.Kind, allowed []authn.Kind) bool {
	return len(allowed) == 0 || slices.Contains(allowed, kind)
}

// ParseKinds parses a comma-separated list such as "mcp,live".
func ParseKinds(s string) ([]authn.Kind, error) {
	var out []authn.Kind
	for f := range strings.SplitSeq(s, ",") {
		k := authn.Kind(strings.TrimSpace(f))
		if k == "" {
			continue
		}
		if !k.Valid() {
			return nil, fmt.Errorf("tools: unknown credential kind %q", k)
		}
		out = append(out, k)
	}
	return out, nil
}
