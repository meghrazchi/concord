package model

import (
	"slices"
	"time"
)

// OAuth 2.1 authorization server state (docs/MCP_AND_TOOLS.md §6, PLAN.md
// §3 block 15). Clients are platform rows (dynamic client registration,
// RFC 7591); grants, authorization codes and tokens belong to one
// organization. No token or code is ever stored in clear: only the SHA-256
// of its random bytes (TokenHashLen bytes).

// OAuthClient is a public client registered with RFC 7591 dynamic client
// registration (token_endpoint_auth_method "none", PKCE required).
type OAuthClient struct {
	// ID is the client_id.
	ID OAuthClientID
	// Name is the client_name the client chose: untrusted text, shown to
	// users only escaped and next to the redirect host.
	Name string
	// RedirectURIs are the exact redirect URIs (https, or http on a
	// loopback address with any port).
	RedirectURIs []string
	// CreatedAt is the registration time.
	CreatedAt time.Time
	// LastUsedAt is the last time the client obtained tokens; zero if
	// never (an unused client is purged early).
	LastUsedAt time.Time
}

// OAuthGrant is one consent: a user allowed a client to act in one
// organization with some scopes, for one resource. It is also the token
// family: every token issued under it is revoked with it, and refresh
// token reuse revokes it.
type OAuthGrant struct {
	// ID is the grant ID.
	ID OAuthGrantID
	// OrgID is the organization the tokens act in.
	OrgID OrgID
	// UserID is the user who consented.
	UserID UserID
	// ClientID is the client the tokens are issued to.
	ClientID OAuthClientID
	// ClientName is the client's name (read from the client; ignored on
	// write).
	ClientName string
	// Scopes are the scopes the user granted.
	Scopes []Scope
	// Resource is the audience of every token (RFC 8707), for example
	// "https://mcp.concord.example/mcp".
	Resource string
	// CreatedAt is the consent time.
	CreatedAt time.Time
	// ExpiresAt ends the grant and every token it issued, regardless of use.
	ExpiresAt time.Time
	// LastUsedAt is the last token issue (code exchange or refresh).
	LastUsedAt time.Time
	// RevokedAt is when the grant was revoked; zero while live.
	RevokedAt time.Time
	// RevokeReason says why: "user", "client", "refresh_reuse",
	// "code_reuse" or "exchange_failed".
	RevokeReason string
}

// Live reports whether the grant can authenticate at now.
func (g OAuthGrant) Live(now time.Time) bool { return g.RevokedAt.IsZero() && now.Before(g.ExpiresAt) }

// Grant revocation reasons.
const (
	OAuthRevokedByUser   = "user"
	OAuthRevokedByClient = "client"
	OAuthRefreshReuse    = "refresh_reuse"
	OAuthCodeReuse       = "code_reuse"
	// OAuthExchangeFailed: a code was presented with the wrong client,
	// redirect URI, PKCE verifier or resource. The code is spent, so the
	// grant could never issue a token; revoking it keeps it out of the
	// user's consent list and the audit trail says why.
	OAuthExchangeFailed = "exchange_failed"
)

// OAuthCode is a single-use authorization code, bound to everything the
// token request must repeat or prove.
type OAuthCode struct {
	// Hash is the SHA-256 of the code; it is the key.
	Hash []byte
	// GrantID is the grant the code was issued under.
	GrantID OAuthGrantID
	// OrgID is the grant's organization.
	OrgID OrgID
	// ClientID is the client the code was issued to.
	ClientID OAuthClientID
	// RedirectURI is the redirect URI of the authorization request.
	RedirectURI string
	// CodeChallenge is the PKCE S256 challenge.
	CodeChallenge string
	// CreatedAt is the issue time.
	CreatedAt time.Time
	// ExpiresAt ends the code (at most 60 s after CreatedAt).
	ExpiresAt time.Time
	// UsedAt is when the code was exchanged; zero while unused.
	UsedAt time.Time
}

// OAuthTokenKind is the kind of a stored token.
type OAuthTokenKind string

// Token kinds.
const (
	OAuthAccessToken  OAuthTokenKind = "access"
	OAuthRefreshToken OAuthTokenKind = "refresh"
)

// Valid reports whether k is a known kind.
func (k OAuthTokenKind) Valid() bool { return k == OAuthAccessToken || k == OAuthRefreshToken }

// OAuthToken is an issued access or refresh token.
type OAuthToken struct {
	// Hash is the SHA-256 of the token; it is the key.
	Hash []byte
	// Kind is access or refresh.
	Kind OAuthTokenKind
	// GrantID is the token's family.
	GrantID OAuthGrantID
	// OrgID is the grant's organization.
	OrgID OrgID
	// Scopes are the token's scopes (a subset of the grant's).
	Scopes []Scope
	// CreatedAt is the issue time.
	CreatedAt time.Time
	// ExpiresAt ends the token.
	ExpiresAt time.Time
	// UsedAt is when a refresh token was rotated; zero while unused.
	UsedAt time.Time
	// RevokedAt is when the token alone was revoked (RFC 7009).
	RevokedAt time.Time
}

// OAuthAccess is an authenticated access token with its grant.
type OAuthAccess struct {
	// Token is the access token.
	Token OAuthToken
	// Grant is its grant.
	Grant OAuthGrant
}

// Principal returns the principal an access token authenticates as: an
// MCP principal (per-token send budget, mcp_token audit actor) identified
// by its grant, with the token's scopes.
func (a OAuthAccess) Principal() Principal {
	return Principal{
		OrgID:   a.Grant.OrgID,
		Kind:    CredentialMCP,
		Scopes:  slices.Clone(a.Token.Scopes),
		GrantID: a.Grant.ID,
		UserID:  a.Grant.UserID,
	}
}

// oauthScopes are the scopes an OAuth client may be granted: the tool
// scopes of the MCP catalog. Management scopes (credentials, members,
// webhooks, suppression writes), marketing sends and audit writes are
// never delegated to an agent.
var oauthScopes = []Scope{
	ScopeMailSearch, ScopeMailRead, ScopeMailDraft, ScopeSendTx, ScopeSendRead, ScopeTemplateWrite,
	ScopeDNSRead, ScopeDNSWrite, ScopeAnalyticsRead, ScopeSuppressionRead, ScopeCampaignDraft, ScopeUsageRead,
	ScopeSettingsRead, ScopeSettingsWrite, ScopeCreditsRead, ScopeAuditRead,
}

// OAuthScopes returns the scopes OAuth clients may be granted (a copy).
func OAuthScopes() []Scope { return slices.Clone(oauthScopes) }

// OAuthGrantable reports whether s may be granted to an OAuth client.
func (s Scope) OAuthGrantable() bool { return slices.Contains(oauthScopes, s) }
