package oauth

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

// AuthorizationRequest are the parameters of an authorization request
// (RFC 6749 §4.1.1, RFC 7636, RFC 8707). state is the adapter's concern: it
// is echoed to the client and never reaches the core.
type AuthorizationRequest struct {
	// ClientID is the registered client.
	ClientID string
	// RedirectURI is required and must match a registered one.
	RedirectURI string
	// ResponseType must be "code".
	ResponseType string
	// CodeChallenge is the PKCE S256 challenge.
	CodeChallenge string
	// CodeChallengeMethod must be "S256".
	CodeChallengeMethod string
	// Scope is the space-separated requested scope (empty: every
	// grantable scope; the user picks at consent).
	Scope string
	// Resource is the protected resource the tokens are for (required).
	Resource string
}

// validRequest is a verified authorization request.
type validRequest struct {
	client      model.OAuthClient
	redirectURI string
	challenge   string
	resource    string
	scopes      []model.Scope
}

// validate checks req in the order RFC 6749 §4.1.2.1 requires: errors about
// the client or redirect URI are never redirected; the rest are.
func (s *Service) validate(ctx context.Context, req AuthorizationRequest) (_ validRequest, err error) {
	id, err := model.ParseOAuthClientID(req.ClientID)
	if err != nil {
		return validRequest{}, oauthError(ErrInvalidRequest, "client_id is missing or unknown", false)
	}
	client, err := s.d.Store.GetOAuthClient(ctx, id)
	if errors.Is(err, model.ErrNotFound) {
		return validRequest{}, oauthError(ErrInvalidRequest, "client_id is missing or unknown", false)
	} else if err != nil {
		return validRequest{}, fmt.Errorf("oauth: client: %w", err)
	}
	redirect, ok := MatchRedirectURI(client.RedirectURIs, req.RedirectURI)
	if !ok {
		return validRequest{}, oauthError(ErrInvalidRequest, "redirect_uri is missing or not registered for this client", false)
	}
	defer func() { err = withRedirectURI(err, redirect) }()
	if req.ResponseType != "code" {
		return validRequest{}, oauthError(ErrUnsupportedResponseType, "response_type must be code", true)
	}
	if req.CodeChallengeMethod != "S256" {
		return validRequest{}, oauthError(ErrInvalidRequest, "PKCE is required: code_challenge_method must be S256", true)
	}
	if !ValidChallenge(req.CodeChallenge) {
		return validRequest{}, oauthError(ErrInvalidRequest, "code_challenge must be the base64url SHA-256 of the code verifier", true)
	}
	resource, err := s.resource(req.Resource, true)
	if err != nil {
		return validRequest{}, err
	}
	scopes, err := ParseScope(req.Scope)
	if err != nil {
		return validRequest{}, err
	}
	return validRequest{client: client, redirectURI: redirect, challenge: req.CodeChallenge, resource: resource, scopes: scopes}, nil
}

// resource checks an RFC 8707 resource parameter against the configured
// resources and returns its canonical form.
func (s *Service) resource(raw string, redirect bool) (string, error) {
	if raw == "" {
		return "", oauthError(ErrInvalidTarget, "the resource parameter is required (RFC 8707)", redirect)
	}
	c, ok := CanonicalResource(raw)
	if !ok || !slices.Contains(s.resources, c) {
		return "", oauthError(ErrInvalidTarget, "resource is not a protected resource of this server", redirect)
	}
	return c, nil
}

// ConsentOrg is an organization the user may grant access to.
type ConsentOrg struct {
	// OrgID is the organization.
	OrgID model.OrgID
	// Name is its display name (empty when it could not be read).
	Name string
	// Role is the user's role.
	Role model.Role
	// Grantable are the requested scopes the role allows.
	Grantable []model.Scope
}

// Consent is what the consent screen shows: the client (its name is
// untrusted), where the code will go, what was asked for, and where the user
// may grant it.
type Consent struct {
	// Client is the requesting client.
	Client model.OAuthClient
	// RedirectURI is the verified redirect URI.
	RedirectURI string
	// Resource is the canonical resource.
	Resource string
	// Scopes are the requested scopes.
	Scopes []model.Scope
	// User is the signed-in user.
	User model.User
	// Orgs are the user's organizations with at least one grantable scope.
	Orgs []ConsentOrg
}

// signedIn resolves the session and requires a confirmed address.
func (s *Service) signedIn(ctx context.Context, sessionToken string) (identity.Current, error) {
	cur, err := s.d.Sessions.Authenticate(ctx, sessionToken)
	if err != nil {
		return identity.Current{}, err //nolint:wrapcheck // ErrUnauthenticated or unavailable, unchanged.
	}
	if !cur.User.EmailVerified() {
		return identity.Current{}, oauthError(ErrAccessDenied, "confirm your e-mail address before you authorize an application", true)
	}
	return cur, nil
}

// grantable returns the scopes of requested that role allows.
func grantable(role model.Role, requested []model.Scope) []model.Scope {
	out := []model.Scope{}
	for _, sc := range requested {
		if role.Can(sc) {
			out = append(out, sc)
		}
	}
	return out
}

// orgName reads an organization's name in its tenant transaction.
func (s *Service) orgName(ctx context.Context, org model.OrgID) string {
	var name string
	err := s.d.Tx.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		o, err := tx.Organizations.GetOrganization(ctx, org)
		name = o.Name
		return err //nolint:wrapcheck // logged below.
	})
	if err != nil {
		s.d.Logger.WarnContext(ctx, "oauth consent: organization name unavailable", "org_id", string(org), "error", err)
		return ""
	}
	return name
}

// StartAuthorization validates an authorization request for the signed-in
// user of sessionToken and returns what the consent screen shows. Errors:
// model.ErrUnauthenticated without a live session (the adapter sends the
// user to sign in); OAuth refusals (Code tells whether to redirect).
func (s *Service) StartAuthorization(ctx context.Context, _ identity.Client, sessionToken string, req AuthorizationRequest) (_ Consent, err error) {
	validated, err := s.validate(ctx, req)
	if err != nil {
		return Consent{}, err
	}
	defer func() { err = withRedirectURI(err, validated.redirectURI) }()
	cur, err := s.signedIn(ctx, sessionToken)
	if err != nil {
		return Consent{}, err
	}
	if err := s.limit(ctx, "authorize:usr:"+string(cur.User.ID), limitAuthorize); err != nil {
		return Consent{}, err
	}
	members, err := s.d.Members.ListUserMemberships(ctx, cur.User.ID)
	if err != nil {
		return Consent{}, fmt.Errorf("oauth: memberships: %w", err)
	}
	out := Consent{Client: validated.client, RedirectURI: validated.redirectURI, Resource: validated.resource, Scopes: validated.scopes, User: cur.User}
	for _, m := range members {
		// An organization whose sign-in rules the session does not meet is
		// not offered.
		switch err := s.d.Sessions.Admit(ctx, cur, m); {
		case errors.Is(err, model.ErrUnavailable):
			return Consent{}, fmt.Errorf("oauth: sign-in rules: %w", err)
		case err != nil:
			continue
		}
		if g := grantable(m.Role, validated.scopes); len(g) > 0 {
			out.Orgs = append(out.Orgs, ConsentOrg{OrgID: m.OrgID, Name: s.orgName(ctx, m.OrgID), Role: m.Role, Grantable: g})
		}
	}
	return out, nil
}

// Decision is the user's answer on the consent screen for one request.
type Decision struct {
	// Request is the authorization request, repeated by the form.
	Request AuthorizationRequest
	// OrgID is the organization the user chose.
	OrgID string
	// Scopes are the scopes the user granted (a subset of the request and
	// of the role).
	Scopes []string
}

// Authorize records the user's consent as a grant and returns a single-use
// authorization code bound to the client, redirect URI, PKCE challenge,
// user, organization, scopes and resource. Every check of
// StartAuthorization runs again, so a forged form gains nothing.
func (s *Service) Authorize(ctx context.Context, caller identity.Client, sessionToken string, decision Decision) (_ string, err error) {
	validated, err := s.validate(ctx, decision.Request)
	if err != nil {
		return "", err
	}
	defer func() { err = withRedirectURI(err, validated.redirectURI) }()
	cur, err := s.signedIn(ctx, sessionToken)
	if err != nil {
		return "", err
	}
	if err := s.limit(ctx, "authorize:usr:"+string(cur.User.ID), limitAuthorize); err != nil {
		return "", err
	}
	org, err := model.ParseOrgID(decision.OrgID)
	if err != nil {
		return "", oauthError(ErrAccessDenied, "choose an organization", true)
	}
	member, err := s.d.Members.GetMembership(ctx, org, cur.User.ID)
	if errors.Is(err, model.ErrNotFound) {
		return "", oauthError(ErrAccessDenied, "you are not a member of that organization", true)
	} else if err != nil {
		return "", fmt.Errorf("oauth: membership: %w", err)
	}
	if err := s.d.Sessions.Admit(ctx, cur, member); errors.Is(err, model.ErrUnavailable) {
		return "", fmt.Errorf("oauth: sign-in rules: %w", err)
	} else if err != nil {
		return "", oauthError(ErrAccessDenied, "your session does not meet that organization's sign-in rules", true)
	}
	scopes, err := s.chosenScopes(member.Role, validated.scopes, decision.Scopes)
	if err != nil {
		return "", err
	}
	gid, err := s.newUUID()
	if err != nil {
		return "", err
	}
	code, hash, err := authn.NewOAuthToken(authn.OAuthCode, s.d.Rand)
	if err != nil {
		return "", fmt.Errorf("oauth: %w", err)
	}
	now := s.d.Clock.Now()
	grant := model.OAuthGrant{
		ID: model.NewOAuthGrantID(gid), OrgID: org, UserID: cur.User.ID, ClientID: validated.client.ID, Scopes: scopes,
		Resource: validated.resource, CreatedAt: now, ExpiresAt: now.Add(s.cfg.GrantTTL),
	}
	if err := s.d.Store.CreateOAuthAuthorization(ctx, grant, model.OAuthCode{
		Hash: hash, GrantID: grant.ID, OrgID: org, ClientID: validated.client.ID, RedirectURI: validated.redirectURI,
		CodeChallenge: validated.challenge, CreatedAt: now, ExpiresAt: now.Add(s.cfg.CodeTTL),
	}); err != nil {
		return "", fmt.Errorf("oauth: authorize: %w", err)
	}
	s.trail(ctx, caller, cur.User.ID, org, ActionConsentGrant, audit.ResultOK)
	if err := s.auditUser(ctx, org, cur.User.ID, caller, ActionConsentGrant); err != nil {
		return "", err
	}
	s.count(ctx, "consent_granted")
	return code, nil
}

// chosenScopes checks the scopes the user picked: at least one, each
// requested by the client and allowed by the role.
func (s *Service) chosenScopes(role model.Role, requested []model.Scope, chosen []string) ([]model.Scope, error) {
	if len(chosen) == 0 {
		return nil, oauthError(ErrAccessDenied, "choose at least one permission", true)
	}
	out := make([]model.Scope, 0, len(chosen))
	for _, raw := range chosen {
		sc := model.Scope(raw)
		if !slices.Contains(requested, sc) || !role.Can(sc) {
			return nil, oauthError(ErrInvalidScope, "scope "+quote(raw)+" was not requested or exceeds your role", true)
		}
		if !slices.Contains(out, sc) {
			out = append(out, sc)
		}
	}
	return out, nil
}

// ListGrants returns the signed-in user's live grants (consents), newest
// first.
func (s *Service) ListGrants(ctx context.Context, sessionToken string) ([]model.OAuthGrant, error) {
	cur, err := s.d.Sessions.Authenticate(ctx, sessionToken)
	if err != nil {
		return nil, err //nolint:wrapcheck // ErrUnauthenticated or unavailable, unchanged.
	}
	list, err := s.d.Store.ListOAuthGrants(ctx, cur.User.ID, s.d.Clock.Now())
	if err != nil {
		return nil, fmt.Errorf("oauth: list grants: %w", err)
	}
	// A single sign-on session belongs to one organization.
	if bound := cur.Session.SSOOrgID; bound != "" {
		list = slices.DeleteFunc(list, func(g model.OAuthGrant) bool { return g.OrgID != bound })
	}
	return list, nil
}

// RevokeGrant revokes one of the signed-in user's grants: every token of
// it stops working at once on every replica (see invalidation.go). Another user's grant is ErrNotFound.
func (s *Service) RevokeGrant(ctx context.Context, caller identity.Client, sessionToken, rawID string) error {
	cur, err := s.d.Sessions.Authenticate(ctx, sessionToken)
	if err != nil {
		return err //nolint:wrapcheck // ErrUnauthenticated or unavailable, unchanged.
	}
	id, err := model.ParseOAuthGrantID(rawID)
	if err != nil {
		return model.ErrNotFound
	}
	if cur.Session.SSOOrgID != "" {
		list, err := s.ListGrants(ctx, sessionToken)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(list, func(g model.OAuthGrant) bool { return g.ID == id }) {
			return model.ErrNotFound
		}
	}
	g, err := s.d.Store.RevokeOAuthGrant(ctx, cur.User.ID, id, s.d.Clock.Now(), model.OAuthRevokedByUser)
	if err != nil {
		return fmt.Errorf("oauth: revoke grant: %w", err)
	}
	s.invalidateGrant(ctx, g.ID)
	s.trail(ctx, caller, cur.User.ID, g.OrgID, ActionConsentRevoke, audit.ResultOK)
	if err := s.auditUser(ctx, g.OrgID, cur.User.ID, caller, ActionConsentRevoke); err != nil {
		return err
	}
	s.count(ctx, "consent_revoked")
	return nil
}
