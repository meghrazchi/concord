-- OAuth 2.1 authorization server (ports.OAuthStore), reached by the identity
-- pool as concord_identity. oauth_clients is a platform table; grants,
-- codes and tokens are tenant tables whose identity_plane policy admits
-- concord_identity. Single use (codes) and rotation (refresh tokens) are
-- conditional UPDATEs, so concurrent callers serialize on the row lock and
-- exactly one of them changes it.

-- name: CreateOAuthClient :exec
INSERT INTO oauth_clients (id, client_name, redirect_uris, created_at)
VALUES (@id, @client_name, @redirect_uris, @created_at);

-- name: GetOAuthClient :one
SELECT id, client_name, redirect_uris, created_at, last_used_at
FROM oauth_clients
WHERE id = @id;

-- name: OAuthClientExists :one
SELECT EXISTS (SELECT 1 FROM oauth_clients WHERE id = @id);

-- name: CreateOAuthGrant :exec
INSERT INTO oauth_grants (id, org_id, user_id, client_id, scopes, resource, created_at, expires_at)
VALUES (@id, @org_id, @user_id, @client_id, @scopes, @resource, @created_at, @expires_at);

-- name: CreateOAuthCode :exec
INSERT INTO oauth_codes (code_hash, grant_id, org_id, client_id, redirect_uri, code_challenge, created_at, expires_at)
VALUES (@code_hash, @grant_id, @org_id, @client_id, @redirect_uri, @code_challenge, @created_at, @expires_at);

-- name: ConsumeOAuthCode :one
UPDATE oauth_codes c SET used_at = @now
FROM oauth_grants g
WHERE c.code_hash = @code_hash AND c.used_at IS NULL AND c.expires_at > @now
  AND g.id = c.grant_id AND g.revoked_at IS NULL AND g.expires_at > @now
RETURNING c.code_hash, c.grant_id, c.org_id, c.client_id, c.redirect_uri, c.code_challenge, c.created_at,
          c.expires_at, c.used_at;

-- name: GetOAuthCodeUse :one
SELECT grant_id, used_at FROM oauth_codes WHERE code_hash = @code_hash;

-- name: GetOAuthGrant :one
SELECT g.id, g.org_id, g.user_id, g.client_id, c.client_name, g.scopes, g.resource, g.created_at, g.expires_at,
       g.last_used_at, g.revoked_at, g.revoke_reason
FROM oauth_grants g JOIN oauth_clients c ON c.id = g.client_id
WHERE g.id = @id;

-- name: LockLiveOAuthGrant :one
SELECT id, org_id, client_id
FROM oauth_grants
WHERE id = @id AND revoked_at IS NULL AND expires_at > @now
FOR UPDATE;

-- name: RevokeOAuthGrant :exec
UPDATE oauth_grants
SET revoked_at = COALESCE(revoked_at, @now), revoke_reason = COALESCE(revoke_reason, @reason)
WHERE id = @id;

-- name: RevokeUserOAuthGrant :execrows
UPDATE oauth_grants
SET revoked_at = COALESCE(revoked_at, @now), revoke_reason = COALESCE(revoke_reason, @reason)
WHERE id = @id AND user_id = @user_id;

-- name: InsertOAuthToken :exec
INSERT INTO oauth_tokens (token_hash, kind, grant_id, org_id, scopes, created_at, expires_at)
VALUES (@token_hash, @kind, @grant_id, @org_id, @scopes, @created_at, @expires_at);

-- name: TouchOAuthGrant :exec
UPDATE oauth_grants SET last_used_at = @now WHERE id = @id;

-- name: TouchOAuthClient :exec
UPDATE oauth_clients SET last_used_at = @now WHERE id = @id;

-- name: RotateOAuthRefreshToken :one
UPDATE oauth_tokens t SET used_at = @now
FROM oauth_grants g
WHERE t.token_hash = @token_hash AND t.kind = 'refresh' AND t.used_at IS NULL AND t.revoked_at IS NULL
  AND t.expires_at > @now AND g.id = t.grant_id AND g.client_id = @client_id
  AND g.revoked_at IS NULL AND g.expires_at > @now
RETURNING t.grant_id;

-- name: GetOAuthTokenOwner :one
SELECT t.kind, t.grant_id, t.used_at, g.client_id
FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id
WHERE t.token_hash = @token_hash;

-- name: GetOAuthAccessToken :one
SELECT t.token_hash, t.grant_id, t.org_id, t.scopes, t.created_at, t.expires_at,
       g.user_id, g.client_id, c.client_name, g.scopes AS grant_scopes, g.resource, g.created_at AS grant_created_at,
       g.expires_at AS grant_expires_at, g.last_used_at AS grant_last_used_at
FROM oauth_tokens t
JOIN oauth_grants g ON g.id = t.grant_id
JOIN oauth_clients c ON c.id = g.client_id
WHERE t.token_hash = @token_hash AND t.kind = 'access' AND t.revoked_at IS NULL AND t.expires_at > @now
  AND g.revoked_at IS NULL AND g.expires_at > @now;

-- name: RevokeOAuthAccessToken :exec
UPDATE oauth_tokens SET revoked_at = COALESCE(revoked_at, @now)
WHERE token_hash = @token_hash AND kind = 'access';

-- name: ListOAuthGrants :many
SELECT g.id, g.org_id, g.user_id, g.client_id, c.client_name, g.scopes, g.resource, g.created_at, g.expires_at,
       g.last_used_at, g.revoked_at, g.revoke_reason
FROM oauth_grants g JOIN oauth_clients c ON c.id = g.client_id
WHERE g.user_id = @user_id AND g.revoked_at IS NULL AND g.expires_at > @now
ORDER BY g.created_at DESC, g.id DESC
LIMIT @max_rows;

-- name: PurgeOAuthClients :execrows
DELETE FROM oauth_clients
WHERE id IN (
    SELECT oc.id FROM oauth_clients oc
    WHERE (oc.last_used_at IS NULL AND oc.created_at < @unused_before)
       OR (oc.last_used_at IS NOT NULL AND oc.last_used_at < @idle_before)
    LIMIT @max_rows
);

-- name: PurgeOAuthGrants :execrows
DELETE FROM oauth_grants
WHERE id IN (
    SELECT og.id FROM oauth_grants og
    WHERE og.expires_at < @dead_before OR og.revoked_at < @dead_before
    LIMIT @max_rows
);

-- name: PurgeOAuthCodes :execrows
DELETE FROM oauth_codes
WHERE code_hash IN (SELECT oc.code_hash FROM oauth_codes oc WHERE oc.expires_at < @dead_before LIMIT @max_rows);

-- name: PurgeOAuthTokens :execrows
DELETE FROM oauth_tokens
WHERE token_hash IN (SELECT ot.token_hash FROM oauth_tokens ot WHERE ot.expires_at < @dead_before LIMIT @max_rows);
