package oauth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// TokenRequest are the parameters of a token request (RFC 6749 §4.1.3 and
// §6, RFC 7636 §4.5, RFC 8707 §2.2).
type TokenRequest struct {
	// GrantType is authorization_code or refresh_token.
	GrantType string
	// ClientID identifies the public client.
	ClientID string
	// Code is the authorization code (authorization_code).
	Code string
	// RedirectURI must equal the authorization request's (authorization_code).
	RedirectURI string
	// CodeVerifier is the PKCE verifier (authorization_code).
	CodeVerifier string
	// RefreshToken is the refresh token (refresh_token).
	RefreshToken string
	// Scope optionally narrows the new access token (refresh_token).
	Scope string
	// Resource, when present, must be the grant's resource.
	Resource string
}

// Tokens is a token response.
type Tokens struct {
	// AccessToken is the bearer token for the resource.
	AccessToken string
	// RefreshToken replaces the one presented (always rotated).
	RefreshToken string
	// ExpiresIn is the access token's lifetime.
	ExpiresIn time.Duration
	// Scopes are the access token's scopes.
	Scopes []model.Scope
	// Resource is the access token's audience.
	Resource string
}

// Token runs the token endpoint for one request.
func (s *Service) Token(ctx context.Context, caller identity.Client, req TokenRequest) (Tokens, error) {
	if err := s.limit(ctx, "token:ip:"+ipKey(caller), limitTokenIP); err != nil {
		return Tokens{}, err
	}
	client, err := s.client(ctx, req.ClientID)
	if err != nil {
		return Tokens{}, err
	}
	if err := s.limit(ctx, "token:client:"+string(client.ID), limitTokenClient); err != nil {
		return Tokens{}, err
	}
	switch req.GrantType {
	case GrantAuthorizationCode:
		return s.exchange(ctx, caller, client, req)
	case GrantRefreshToken:
		return s.refresh(ctx, caller, client, req)
	case "":
		return Tokens{}, oauthError(ErrInvalidRequest, "grant_type is required", false)
	default:
		return Tokens{}, oauthError(ErrUnsupportedGrantType, "grant_type must be authorization_code or refresh_token", false)
	}
}

// client resolves a public client; unknown is invalid_client.
func (s *Service) client(ctx context.Context, raw string) (model.OAuthClient, error) {
	id, err := model.ParseOAuthClientID(raw)
	if err != nil {
		return model.OAuthClient{}, oauthError(ErrInvalidClient, "unknown client_id", false)
	}
	client, err := s.d.Store.GetOAuthClient(ctx, id)
	if errors.Is(err, model.ErrNotFound) {
		return model.OAuthClient{}, oauthError(ErrInvalidClient, "unknown client_id", false)
	} else if err != nil {
		return model.OAuthClient{}, fmt.Errorf("oauth: client: %w", err)
	}
	return client, nil
}

var errBadGrant = oauthError(ErrInvalidGrant, "the code or refresh token is invalid, expired, revoked or was issued to another client", false)

// exchange redeems an authorization code. The code is spent by the first
// attempt whatever its outcome; a replayed code revokes its grant.
func (s *Service) exchange(ctx context.Context, caller identity.Client, client model.OAuthClient, req TokenRequest) (Tokens, error) {
	if req.Code == "" || req.RedirectURI == "" || req.CodeVerifier == "" {
		return Tokens{}, oauthError(ErrInvalidRequest, "code, redirect_uri and code_verifier are required", false)
	}
	hash, err := authn.ParseOAuthToken(authn.OAuthCode, req.Code)
	if err != nil {
		return Tokens{}, errBadGrant
	}
	now := s.d.Clock.Now()
	code, grant, err := s.d.Store.ConsumeOAuthCode(ctx, hash, now)
	switch {
	case errors.Is(err, model.ErrConflict):
		s.reused(ctx, caller, client, grant, "code_reuse", ActionCodeReuse)
		return Tokens{}, errBadGrant
	case errors.Is(err, model.ErrNotFound):
		return Tokens{}, errBadGrant
	case err != nil:
		return Tokens{}, fmt.Errorf("oauth: consume code: %w", err)
	}
	if err := redeemable(code, grant, client, req); err != nil {
		// The code is spent; its grant can never issue a token.
		if _, rerr := s.d.Store.RevokeOAuthGrant(ctx, grant.UserID, grant.ID, now, model.OAuthExchangeFailed); rerr != nil {
			s.d.Logger.WarnContext(ctx, "oauth: revoking a failed exchange's grant failed", "grant_id", string(grant.ID), "error", rerr)
		}
		s.count(ctx, "exchange_failed")
		s.bestEffort(ctx, ActionExchangeFailed, s.auditGrant(ctx, grant, caller, ActionExchangeFailed, string(reason.InvalidArgument)))
		return Tokens{}, err
	}
	if _, err := s.member(ctx, grant); err != nil {
		return Tokens{}, err
	}
	out, tokens, err := s.mint(grant, grant.Scopes, now)
	if err != nil {
		return Tokens{}, err
	}
	if err := s.d.Store.IssueOAuthTokens(ctx, grant.ID, tokens, now); errors.Is(err, model.ErrNotFound) {
		return Tokens{}, errBadGrant
	} else if err != nil {
		return Tokens{}, fmt.Errorf("oauth: issue tokens: %w", err)
	}
	s.count(ctx, "token_issued")
	s.bestEffort(ctx, ActionTokenIssue, s.auditGrant(ctx, grant, caller, ActionTokenIssue, ""))
	return out, nil
}

// reused handles a replayed code or refresh token: the store already
// revoked the grant; this clears the cache, counts, logs and audits it.
func (s *Service) reused(ctx context.Context, c identity.Client, client model.OAuthClient, grant model.OAuthGrant, event, action string) {
	s.invalidateGrant(ctx, grant.ID)
	s.count(ctx, event)
	s.d.Logger.WarnContext(ctx, "oauth credential replayed; grant revoked", "event", event, "grant_id", string(grant.ID), "client_id", string(client.ID))
	s.bestEffort(ctx, action, s.auditGrant(ctx, grant, c, action, string(reason.Unauthenticated)))
}

// redeemable checks a consumed code against the token request: the same
// client, redirect URI and resource, and the PKCE verifier.
func redeemable(code model.OAuthCode, grant model.OAuthGrant, client model.OAuthClient, req TokenRequest) error {
	if req.Resource != "" {
		r, ok := CanonicalResource(req.Resource)
		if !ok || subtle.ConstantTimeCompare([]byte(r), []byte(grant.Resource)) != 1 {
			return oauthError(ErrInvalidTarget, "resource does not match the authorization request", false)
		}
	}
	if code.ClientID != client.ID || subtle.ConstantTimeCompare([]byte(code.RedirectURI), []byte(req.RedirectURI)) != 1 ||
		!VerifyPKCE(req.CodeVerifier, code.CodeChallenge) {
		return oauthError(ErrInvalidGrant, "the code, redirect_uri, client or code_verifier does not match the authorization request", false)
	}
	return nil
}

// member re-checks that the grant's user still belongs to its organization
// and returns the role; a user who left (or lost every scope) no longer
// gets tokens.
func (s *Service) member(ctx context.Context, g model.OAuthGrant) (model.Role, error) {
	membership, err := s.d.Members.GetMembership(ctx, g.OrgID, g.UserID)
	if errors.Is(err, model.ErrNotFound) {
		return "", errBadGrant
	} else if err != nil {
		return "", fmt.Errorf("oauth: membership: %w", err)
	}
	if len(grantable(membership.Role, g.Scopes)) == 0 {
		return "", errBadGrant
	}
	if err := s.requireUsableOrganization(ctx, g.OrgID); err != nil {
		return "", err
	}
	return membership.Role, nil
}

// requireUsableOrganization refuses the grant of an organization that is
// suspended or has a pending deletion (errBadGrant, like a user who left).
// Cached access tokens do not see a lock by themselves: the organization
// service calls InvalidateOrg when it locks an organization.
func (s *Service) requireUsableOrganization(ctx context.Context, org model.OrgID) error {
	o, err := s.d.Organizations.GetOrganization(ctx, org)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return errBadGrant
	case err != nil:
		return fmt.Errorf("oauth: organization: %w", err)
	case o.Locked():
		return errBadGrant
	}
	return nil
}

// mint creates an access and a refresh token for grant, neither outliving
// it.
func (s *Service) mint(grant model.OAuthGrant, scopes []model.Scope, now time.Time) (Tokens, []model.OAuthToken, error) {
	accessToken, accessHash, err := authn.NewOAuthToken(authn.OAuthAccess, s.d.Rand)
	if err != nil {
		return Tokens{}, nil, fmt.Errorf("oauth: %w", err)
	}
	refreshToken, refreshHash, err := authn.NewOAuthToken(authn.OAuthRefresh, s.d.Rand)
	if err != nil {
		return Tokens{}, nil, fmt.Errorf("oauth: %w", err)
	}
	accessEnd := minTime(now.Add(s.cfg.AccessTTL), grant.ExpiresAt)
	refreshEnd := minTime(now.Add(s.cfg.RefreshTTL), grant.ExpiresAt)
	tokens := []model.OAuthToken{
		{Hash: accessHash, Kind: model.OAuthAccessToken, GrantID: grant.ID, OrgID: grant.OrgID, Scopes: scopes, CreatedAt: now, ExpiresAt: accessEnd},
		{Hash: refreshHash, Kind: model.OAuthRefreshToken, GrantID: grant.ID, OrgID: grant.OrgID, Scopes: grant.Scopes, CreatedAt: now, ExpiresAt: refreshEnd},
	}
	return Tokens{
		AccessToken: accessToken, RefreshToken: refreshToken, ExpiresIn: accessEnd.Sub(now), Scopes: slices.Clone(scopes), Resource: grant.Resource,
	}, tokens, nil
}

// narrowed returns the scopes of a refreshed access token: the grant's,
// or the requested subset of them. A resource, when given, must be the
// grant's.
func narrowed(g model.OAuthGrant, resource string, requested []model.Scope) ([]model.Scope, error) {
	if resource != "" && subtle.ConstantTimeCompare([]byte(resource), []byte(g.Resource)) != 1 {
		return nil, oauthError(ErrInvalidTarget, "resource does not match the grant", false)
	}
	if requested == nil {
		return g.Scopes, nil
	}
	for _, sc := range requested {
		if !slices.Contains(g.Scopes, sc) {
			return nil, oauthError(ErrInvalidScope, "scope "+quote(string(sc))+" was not granted", false)
		}
	}
	return requested, nil
}

// noRedirect returns an OAuth refusal that the adapter must not redirect
// (token endpoint errors are always direct responses).
func noRedirect(err error) error {
	var rej *model.RejectionError
	if !errors.As(err, &rej) {
		return err
	}
	c := *rej
	c.Metadata = maps.Clone(rej.Metadata)
	c.Metadata[MetaRedirect] = "false"
	return &c
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// refresh rotates a refresh token. Reuse of a rotated token revokes the
// whole grant (RFC 9700 §4.14.2).
func (s *Service) refresh(ctx context.Context, caller identity.Client, client model.OAuthClient, req TokenRequest) (Tokens, error) {
	if req.RefreshToken == "" {
		return Tokens{}, oauthError(ErrInvalidRequest, "refresh_token is required", false)
	}
	hash, err := authn.ParseOAuthToken(authn.OAuthRefresh, req.RefreshToken)
	if err != nil {
		return Tokens{}, errBadGrant
	}
	var requested []model.Scope
	if req.Scope != "" {
		if requested, err = ParseScope(req.Scope); err != nil {
			return Tokens{}, noRedirect(err)
		}
	}
	resource := ""
	if req.Resource != "" {
		r, ok := CanonicalResource(req.Resource)
		if !ok {
			return Tokens{}, oauthError(ErrInvalidTarget, "resource is not a protected resource of this server", false)
		}
		resource = r
	}
	now := s.d.Clock.Now()
	var out Tokens
	grant, err := s.d.Store.RotateOAuthRefreshToken(ctx, hash, client.ID, now, func(g model.OAuthGrant) ([]model.OAuthToken, error) {
		scopes, err := narrowed(g, resource, requested)
		if err != nil {
			return nil, err
		}
		t, tokens, err := s.mint(g, scopes, now)
		out = t
		return tokens, err
	})
	switch {
	case errors.Is(err, model.ErrConflict):
		s.reused(ctx, caller, client, grant, "refresh_reuse", ActionRefreshReuse)
		return Tokens{}, errBadGrant
	case errors.Is(err, model.ErrNotFound):
		return Tokens{}, errBadGrant
	case err != nil:
		if _, _, ok := Code(err); ok {
			return Tokens{}, err //nolint:wrapcheck // the refusal narrowed returned, unchanged.
		}
		return Tokens{}, fmt.Errorf("oauth: rotate: %w", err)
	}
	if _, err := s.member(ctx, grant); err != nil {
		// The user left the organization: end the grant instead of
		// handing out tokens that would fail anyway.
		if _, rerr := s.d.Store.RevokeOAuthGrant(ctx, grant.UserID, grant.ID, now, model.OAuthRevokedByUser); rerr != nil {
			s.d.Logger.WarnContext(ctx, "oauth: revoking a former member's grant failed", "grant_id", string(grant.ID), "error", rerr)
		}
		s.invalidateGrant(ctx, grant.ID)
		return Tokens{}, err
	}
	s.count(ctx, "token_refreshed")
	s.bestEffort(ctx, ActionTokenRefresh, s.auditGrant(ctx, grant, caller, ActionTokenRefresh, ""))
	return out, nil
}

// Revoke revokes a token issued to clientID (RFC 7009): a refresh token
// ends its whole grant, an access token only itself. Unknown tokens, and
// tokens of another client, are not an error (the endpoint answers 200
// either way); an unknown client is invalid_client.
func (s *Service) Revoke(ctx context.Context, caller identity.Client, clientID, token string) error {
	if err := s.limit(ctx, "revoke:ip:"+ipKey(caller), limitRevokeIP); err != nil {
		return err
	}
	client, err := s.client(ctx, clientID)
	if err != nil {
		return err
	}
	if token == "" {
		return oauthError(ErrInvalidRequest, "token is required", false)
	}
	var hash []byte
	for _, kind := range []authn.OAuthKind{authn.OAuthAccess, authn.OAuthRefresh} {
		if h, err := authn.ParseOAuthToken(kind, token); err == nil {
			hash = h
		}
	}
	if hash == nil {
		return nil
	}
	grant, err := s.d.Store.RevokeOAuthToken(ctx, hash, client.ID, s.d.Clock.Now())
	if errors.Is(err, model.ErrNotFound) {
		return nil
	} else if err != nil {
		return fmt.Errorf("oauth: revoke: %w", err)
	}
	if authn.IsOAuthAccessToken(token) {
		s.invalidateToken(ctx, token, grant.ID)
		s.count(ctx, "access_token_revoked")
	} else {
		s.invalidateGrant(ctx, grant.ID)
		s.count(ctx, "grant_revoked_by_client")
	}
	s.bestEffort(ctx, ActionTokenRevoke, s.auditGrant(ctx, grant, caller, ActionTokenRevoke, ""))
	return nil
}

// AuthenticateAccessToken resolves an OAuth access token presented to
// audience (the protected resource the caller serves). A malformed,
// unknown, expired or revoked token, a token of another audience, and a
// token whose user left the organization are all model.ErrUnauthenticated.
// The principal carries the token's scopes narrowed to what the user's role
// still allows. Successful results are cached for CacheTTL (never past the
// token's expiry); a revocation, a grant or client ending, or an organization
// suspension evicts them at once here and on the other replicas
// (invalidation.go).
func (s *Service) AuthenticateAccessToken(ctx context.Context, token, audience string) (model.Principal, error) {
	hash, err := authn.ParseOAuthToken(authn.OAuthAccess, token)
	if err != nil {
		return model.Principal{}, model.ErrUnauthenticated
	}
	aud, ok := CanonicalResource(audience)
	if !ok {
		return model.Principal{}, model.ErrUnauthenticated
	}
	now := s.d.Clock.Now()
	key := s.cacheKey(token)
	cached, ok := s.cache.get(key, now)
	principal, resource := cached.principal, cached.resource
	if !ok {
		gen := s.cache.generation()
		access, err := s.d.Store.GetOAuthAccessToken(ctx, hash, now)
		if errors.Is(err, model.ErrNotFound) {
			return model.Principal{}, model.ErrUnauthenticated
		} else if err != nil {
			s.d.Logger.WarnContext(ctx, "oauth access token lookup failed", "error", err)
			return model.Principal{}, fmt.Errorf("oauth: lookup: %w", model.ErrUnavailable)
		}
		role, err := s.member(ctx, access.Grant)
		if errors.Is(err, errBadGrant) {
			return model.Principal{}, model.ErrUnauthenticated
		} else if err != nil {
			return model.Principal{}, fmt.Errorf("oauth: %w", model.ErrUnavailable)
		}
		principal = access.Principal()
		principal.Scopes = grantable(role, principal.Scopes)
		resource = access.Grant.Resource
		s.cache.put(key, cacheEntry{
			principal: principal, clientID: access.Grant.ClientID, resource: resource,
			cachedAt: now, expires: minTime(now.Add(s.cfg.CacheTTL), access.Token.ExpiresAt),
		}, now, gen)
	}
	if subtle.ConstantTimeCompare([]byte(resource), []byte(aud)) != 1 {
		return model.Principal{}, model.ErrUnauthenticated
	}
	return principal, nil
}
