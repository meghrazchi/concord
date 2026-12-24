// Package rpc mounts the Mail Core ConnectRPC handlers. Every handler runs
// behind the authentication interceptor, which resolves the bearer credential
// to a model.Principal and stores it in the request context; handlers and use
// cases read it with PrincipalFrom and never trust tenant identifiers from
// request bodies.
package rpc

import (
	"context"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Authenticator resolves a presented secret (API, SMTP or MCP key) to the
// principal it authenticates. Implemented by the credential use case.
type Authenticator interface {
	// Authenticate returns the principal of secret. Errors:
	// model.ErrUnauthenticated when the secret is malformed, unknown, revoked
	// or wrong (indistinguishably, in constant time per key); ErrUnavailable
	// when the store cannot be reached.
	Authenticate(ctx context.Context, secret string) (model.Principal, error)
}

// AccessTokenAuthenticator resolves OAuth access tokens (implemented by
// *oauth.Service).
type AccessTokenAuthenticator interface {
	// AuthenticateAccessToken returns the principal of an access token
	// presented to the protected resource audience. Errors:
	// model.ErrUnauthenticated for a bad, expired, revoked or other-audience
	// token; ErrUnavailable when the store cannot be reached.
	AuthenticateAccessToken(ctx context.Context, token, audience string) (model.Principal, error)
}

// SessionAuthenticator resolves a console session to the principal it acts as
// in one organization (implemented by *identity.Service).
type SessionAuthenticator interface {
	// SessionPrincipal returns the principal of the session token in org
	// (empty: the user's only organization). Errors: model.ErrUnauthenticated
	// for an unknown, revoked or expired session; model.ErrNotFound when the
	// user is not a member of org; model.ErrInvalid when org is needed.
	SessionPrincipal(ctx context.Context, token string, org model.OrgID) (model.Principal, error)
}

// AccessRuleSource reads what an organization requires of its callers
// (implemented by *settings.Service).
type AccessRuleSource interface {
	// AccessRules returns the organization's access rules.
	AccessRules(ctx context.Context, orgID model.OrgID) (model.AccessRules, error)
}

type principalKey struct{}

// WithPrincipal returns a context carrying p.
func WithPrincipal(ctx context.Context, p model.Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the principal stored by WithPrincipal. ok is false
// when there is none or it has no organization, so callers fail closed.
func PrincipalFrom(ctx context.Context) (p model.Principal, ok bool) {
	p, ok = ctx.Value(principalKey{}).(model.Principal)
	return p, ok && p.OrgID != ""
}

// RequirePrincipal returns the principal and checks that it holds every scope
// in scopes. Errors: model.ErrUnauthenticated without a principal;
// model.ErrPermissionDenied when a scope is missing.
func RequirePrincipal(ctx context.Context, scopes ...model.Scope) (model.Principal, error) {
	p, ok := PrincipalFrom(ctx)
	if !ok {
		return model.Principal{}, model.ErrUnauthenticated
	}
	if !p.HasAllScopes(scopes...) {
		return model.Principal{}, model.ErrPermissionDenied
	}
	return p, nil
}
