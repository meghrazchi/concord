package ports

import (
	"context"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// MaxOAuthGrantsListed bounds ListOAuthGrants.
const MaxOAuthGrantsListed = 100

// OAuthPurge says what PurgeOAuth deletes at Now.
type OAuthPurge struct {
	// Now is the current time.
	Now time.Time
	// UnusedClientsBefore: clients that never obtained a token and were
	// registered before it are deleted.
	UnusedClientsBefore time.Time
	// IdleClientsBefore: clients last used before it are deleted with
	// their grants.
	IdleClientsBefore time.Time
	// DeadBefore: codes, tokens and grants that expired or were revoked
	// before it are deleted (kept a while for reuse detection and audit).
	DeadBefore time.Time
	// Limit bounds the rows of each kind deleted in one call.
	Limit int
}

// OAuthPurged counts what PurgeOAuth deleted.
type OAuthPurged struct {
	// Clients is the number of clients deleted.
	Clients int
	// Grants is the number of grants deleted.
	Grants int
	// Codes is the number of authorization codes deleted.
	Codes int
	// Tokens is the number of tokens deleted.
	Tokens int
}

// OAuthStore persists the OAuth 2.1 authorization server (PLAN.md §3 block
// 15): dynamically registered clients (platform rows), and grants,
// authorization codes and tokens (rows of one organization). The
// PostgreSQL driver runs on the identity pool (concord_identity), because
// codes and tokens are looked up by hash before their organization is
// known. The contract suite is porttest.RunOAuthStoreSuite.
//
// Codes and tokens are never passed to the store, only their SHA-256
// (model.TokenHashLen bytes). The single-use and rotation methods are
// atomic across processes: of concurrent calls with the same hash exactly
// one succeeds. Errors follow the package rules (ErrNotFound, ErrConflict,
// ErrInvalid).
type OAuthStore interface {
	// CreateOAuthClient stores c. Errors: ErrConflict when the ID exists;
	// ErrInvalid for an empty ID or Name, no redirect URI, or a zero
	// CreatedAt.
	CreateOAuthClient(ctx context.Context, c model.OAuthClient) error
	// GetOAuthClient returns a client. Errors: ErrNotFound.
	GetOAuthClient(ctx context.Context, id model.OAuthClientID) (model.OAuthClient, error)

	// CreateOAuthAuthorization stores a new grant and the authorization
	// code issued under it, atomically. Errors: ErrNotFound when the client
	// or user does not exist; ErrConflict when the grant ID or code hash
	// exists; ErrInvalid for a missing field, a hash that is not
	// model.TokenHashLen bytes, or a code that does not belong to the grant.
	CreateOAuthAuthorization(ctx context.Context, g model.OAuthGrant, code model.OAuthCode) error
	// ConsumeOAuthCode marks the code with hash used at now and returns it
	// with its grant, atomically. Errors: ErrNotFound for an unknown or
	// expired code, or one whose grant is no longer live (nothing changes);
	// ErrConflict for a code that was already used: the grant is revoked
	// with model.OAuthCodeReuse (it is returned, for the audit trail).
	ConsumeOAuthCode(ctx context.Context, hash []byte, now time.Time) (model.OAuthCode, model.OAuthGrant, error)
	// IssueOAuthTokens stores tokens under their grant, which must be live
	// at now, and records the use on the grant and its client. Errors:
	// ErrNotFound when the grant does not exist or is not live; ErrConflict
	// when a hash exists; ErrInvalid for a malformed token.
	IssueOAuthTokens(ctx context.Context, grantID model.OAuthGrantID, tokens []model.OAuthToken, now time.Time) error
	// RotateOAuthRefreshToken consumes the unused, unexpired refresh token
	// with hash, issued to clientID under a live grant, and stores the
	// tokens next returns for that grant (the store fills in their GrantID
	// and OrgID) in the same transaction. It returns the grant. next runs
	// once, inside the transaction, and must not block; its error rolls
	// everything back and is returned unchanged. Errors: ErrNotFound for an
	// unknown, expired, revoked or other-client token, or a dead grant
	// (nothing changes); ErrConflict for a token that was already rotated:
	// the whole grant is revoked with model.OAuthRefreshReuse and returned
	// (next is not called).
	RotateOAuthRefreshToken(ctx context.Context, hash []byte, clientID model.OAuthClientID, now time.Time,
		next func(g model.OAuthGrant) ([]model.OAuthToken, error)) (model.OAuthGrant, error)
	// GetOAuthAccessToken returns the access token with hash and its grant
	// when both are live at now. Errors: ErrNotFound otherwise.
	GetOAuthAccessToken(ctx context.Context, hash []byte, now time.Time) (model.OAuthAccess, error)
	// RevokeOAuthToken revokes the token with hash if it was issued to
	// clientID (RFC 7009): a refresh token revokes its whole grant with
	// model.OAuthRevokedByClient, an access token only itself. It returns
	// the grant of a revoked token. Errors: ErrNotFound for an unknown or
	// other-client token (the caller answers success either way).
	RevokeOAuthToken(ctx context.Context, hash []byte, clientID model.OAuthClientID, now time.Time) (model.OAuthGrant, error)

	// ListOAuthGrants returns the user's grants that are live at now,
	// newest first, with their client names, at most
	// MaxOAuthGrantsListed.
	ListOAuthGrants(ctx context.Context, userID model.UserID, now time.Time) ([]model.OAuthGrant, error)
	// RevokeOAuthGrant revokes one of the user's grants at now with reason
	// and returns it (revoking a revoked grant keeps the first time and
	// reason). Errors: ErrNotFound, also for another user's grant.
	RevokeOAuthGrant(ctx context.Context, userID model.UserID, id model.OAuthGrantID, now time.Time, reason string) (model.OAuthGrant, error)

	// PurgeOAuth deletes what p selects and reports the counts. Safe to run
	// concurrently on every replica.
	PurgeOAuth(ctx context.Context, p OAuthPurge) (OAuthPurged, error)
}
