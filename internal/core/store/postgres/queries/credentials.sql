-- name: CreateCredential :exec
INSERT INTO credentials (id, org_id, name, kind, key_id, secret_hash, scopes, domain_id, allowed_from, created_at)
VALUES (@id, @org_id, @name, @kind, @key_id, @secret_hash, @scopes, sqlc.narg('domain_id'), sqlc.narg('allowed_from'), @created_at);

-- name: GetCredentialByKeyID :one
-- Cross-tenant through the SECURITY DEFINER function (authentication).
SELECT id, org_id, name, kind, key_id, secret_hash, scopes, domain_id, allowed_from, created_at, last_used_at, revoked_at
FROM concord_credential_by_key_id(@key_id::text);

-- name: GetCredential :one
SELECT id, org_id, name, kind, key_id, secret_hash, scopes, domain_id, allowed_from, created_at, last_used_at, revoked_at
FROM credentials
WHERE org_id = @org_id AND id = @id;

-- name: RevokeCredential :one
UPDATE credentials
SET revoked_at = COALESCE(revoked_at, @revoked_at::timestamptz)
WHERE org_id = @org_id AND id = @id
RETURNING id, org_id, name, kind, key_id, secret_hash, scopes, domain_id, allowed_from, created_at, last_used_at, revoked_at;

-- name: TouchCredential :execrows
UPDATE credentials
SET last_used_at = GREATEST(last_used_at, @used_at::timestamptz)
WHERE org_id = @org_id AND id = @id;

-- name: ListCredentials :many
SELECT id, org_id, name, kind, key_id, secret_hash, scopes, domain_id, allowed_from, created_at, last_used_at, revoked_at
FROM credentials
WHERE org_id = @org_id
  AND (@include_revoked::boolean OR revoked_at IS NULL)
  AND (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: RevokeDomainCredentials :many
-- Only the live credentials bound to the domain; an earlier revocation
-- keeps its time. At most row_limit per call; the caller repeats until a
-- call returns fewer rows.
UPDATE credentials
SET revoked_at = @revoked_at::timestamptz
WHERE id IN (
    SELECT live.id FROM credentials AS live
    WHERE live.org_id = @org_id AND live.domain_id = @domain_id AND live.revoked_at IS NULL
    ORDER BY live.id
    LIMIT @row_limit
)
RETURNING id;
