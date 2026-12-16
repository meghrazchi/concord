-- name: GetInboundSettings :one
SELECT org_id, domain_id, enabled, shard, updated_at
FROM inbound_settings
WHERE org_id = @org_id AND domain_id = @domain_id;

-- name: PutInboundSettings :exec
INSERT INTO inbound_settings (org_id, domain_id, enabled, shard, updated_at)
VALUES (@org_id, @domain_id, @enabled, @shard, @updated_at)
ON CONFLICT (org_id, domain_id) DO UPDATE
SET enabled = EXCLUDED.enabled, shard = EXCLUDED.shard, updated_at = EXCLUDED.updated_at;

-- name: ListInboundDomains :many
-- Cross-tenant through the SECURITY DEFINER function (the inbox
-- reconciler); the function caps the page at 1000 rows.
SELECT id, org_id, name
FROM concord_inbound_domains(@shard::text, @after_id::uuid, @row_limit::bigint)
LIMIT 1000;

-- name: ClaimInboxAddress :exec
INSERT INTO inbox_addresses (org_id, domain_id, local_part, owner_kind, owner_id)
VALUES (@org_id, @domain_id, @local_part, @owner_kind, @owner_id);

-- name: ReleaseInboxAddress :exec
DELETE FROM inbox_addresses
WHERE org_id = @org_id AND domain_id = @domain_id AND local_part = @local_part
  AND owner_kind = @owner_kind AND owner_id = @owner_id;

-- name: CreateMailbox :exec
INSERT INTO mailboxes (id, org_id, domain_id, local_part, quota_bytes, owner_user_id, active, status,
                       status_reason, created_at, updated_at, retention_days)
VALUES (@id, @org_id, @domain_id, @local_part, @quota_bytes, sqlc.narg('owner_user_id'), @active, @status,
        sqlc.narg('status_reason'), @created_at, @updated_at, @retention_days);

-- name: LockOrgMailboxCreation :exec
-- Serializes the mailbox creates of one organization until the transaction
-- ends, so the count before an insert cannot go stale (mailboxes.max_count).
-- A hash collision only serializes the creates of two organizations.
SELECT pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended(@lock_key::text, 0));

-- name: CountMailboxes :one
SELECT count(*) FROM mailboxes WHERE org_id = @org_id;

-- name: GetMailbox :one
SELECT id, org_id, domain_id, local_part, quota_bytes, owner_user_id, active, status, status_reason,
       created_at, updated_at, retention_days
FROM mailboxes
WHERE org_id = @org_id AND domain_id = @domain_id AND id = @id;

-- name: GetMailboxByLocalPart :one
SELECT id, org_id, domain_id, local_part, quota_bytes, owner_user_id, active, status, status_reason,
       created_at, updated_at, retention_days
FROM mailboxes
WHERE org_id = @org_id AND domain_id = @domain_id AND local_part = @local_part;

-- name: ListMailboxes :many
SELECT id, org_id, domain_id, local_part, quota_bytes, owner_user_id, active, status, status_reason,
       created_at, updated_at, retention_days
FROM mailboxes
WHERE org_id = @org_id AND domain_id = @domain_id
  AND (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: UpdateMailbox :one
UPDATE mailboxes
SET quota_bytes = @quota_bytes, owner_user_id = sqlc.narg('owner_user_id'), active = @active,
    retention_days = @retention_days,
    status = 'provisioning', status_reason = NULL, updated_at = @updated_at
WHERE org_id = @org_id AND id = @id
RETURNING id, org_id, domain_id, local_part, quota_bytes, owner_user_id, active, status, status_reason,
          created_at, updated_at, retention_days;

-- name: MailboxExists :one
SELECT EXISTS (SELECT 1 FROM mailboxes WHERE org_id = @org_id AND id = @id);

-- name: SetMailboxStatus :execrows
UPDATE mailboxes
SET status = @status, status_reason = sqlc.narg('status_reason')
WHERE org_id = @org_id AND id = @id AND updated_at = @observed_updated_at;

-- name: DeleteMailbox :one
DELETE FROM mailboxes
WHERE org_id = @org_id AND domain_id = @domain_id AND id = @id
RETURNING local_part;

-- name: CreateAlias :exec
INSERT INTO aliases (id, org_id, domain_id, local_part, targets, created_at)
VALUES (@id, @org_id, @domain_id, @local_part, @targets, @created_at);

-- name: GetAliasByLocalPart :one
SELECT id, org_id, domain_id, local_part, targets, created_at
FROM aliases
WHERE org_id = @org_id AND domain_id = @domain_id AND local_part = @local_part;

-- name: ListAliases :many
SELECT id, org_id, domain_id, local_part, targets, created_at
FROM aliases
WHERE org_id = @org_id AND domain_id = @domain_id
  AND (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: DeleteAlias :one
DELETE FROM aliases
WHERE org_id = @org_id AND domain_id = @domain_id AND id = @id
RETURNING local_part;

-- name: CreateInboundRoute :exec
INSERT INTO inbound_routes (id, org_id, domain_id, pattern, webhook_url, strip_replies, secret_enc, created_at)
VALUES (@id, @org_id, @domain_id, @pattern, @webhook_url, @strip_replies, @secret_enc, @created_at);

-- name: GetInboundRoute :one
SELECT id, org_id, domain_id, pattern, webhook_url, strip_replies, secret_enc, created_at
FROM inbound_routes
WHERE org_id = @org_id AND domain_id = @domain_id AND id = @id;

-- name: ListInboundRoutes :many
SELECT id, org_id, domain_id, pattern, webhook_url, strip_replies, secret_enc, created_at
FROM inbound_routes
WHERE org_id = @org_id AND domain_id = @domain_id
  AND (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: CountInboundRoutes :one
SELECT count(*) FROM inbound_routes WHERE org_id = @org_id AND domain_id = @domain_id;

-- name: DeleteInboundRoute :execrows
DELETE FROM inbound_routes WHERE org_id = @org_id AND domain_id = @domain_id AND id = @id;

-- name: CountDomainMailboxes :one
SELECT count(*) FROM mailboxes WHERE org_id = @org_id AND domain_id = @domain_id;

-- name: CountDomainAliases :one
SELECT count(*) FROM aliases WHERE org_id = @org_id AND domain_id = @domain_id;
