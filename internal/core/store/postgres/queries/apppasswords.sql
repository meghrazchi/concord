-- name: CreateAppPassword :execrows
-- Inserts only when the mailbox belongs to the tenant (a foreign-key check
-- bypasses row-level security); zero rows means the mailbox is not found.
INSERT INTO app_passwords (id, org_id, mailbox_id, label, key_id, secret_hash, created_at)
SELECT @id, m.org_id, m.id, @label, @key_id, @secret_hash, @created_at
FROM mailboxes AS m
WHERE m.org_id = @org_id AND m.id = @mailbox_id;

-- name: GetAppPassword :one
SELECT id, org_id, mailbox_id, label, key_id, secret_hash, created_at, last_used_at, revoked_at
FROM app_passwords
WHERE org_id = @org_id AND mailbox_id = @mailbox_id AND id = @id;

-- name: GetAppPasswordByKeyID :one
SELECT id, org_id, mailbox_id, label, key_id, secret_hash, created_at, last_used_at, revoked_at
FROM app_passwords
WHERE org_id = @org_id AND mailbox_id = @mailbox_id AND key_id = @key_id;

-- name: ListAppPasswords :many
SELECT id, org_id, mailbox_id, label, key_id, secret_hash, created_at, last_used_at, revoked_at
FROM app_passwords
WHERE org_id = @org_id AND mailbox_id = @mailbox_id
  AND (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: LockMailboxForAppPasswords :one
-- Serializes the creates of one mailbox's app passwords until the
-- transaction ends (NO KEY UPDATE does not block inserts that reference the
-- mailbox elsewhere).
SELECT id FROM mailboxes
WHERE org_id = @org_id AND id = @mailbox_id
FOR NO KEY UPDATE;

-- name: CountActiveAppPasswords :one
SELECT count(*) FROM app_passwords
WHERE org_id = @org_id AND mailbox_id = @mailbox_id AND revoked_at IS NULL;

-- name: RevokeAppPassword :one
-- The first revocation time is kept.
UPDATE app_passwords
SET revoked_at = COALESCE(revoked_at, @revoked_at)
WHERE org_id = @org_id AND mailbox_id = @mailbox_id AND id = @id
RETURNING id, org_id, mailbox_id, label, key_id, secret_hash, created_at, last_used_at, revoked_at;

-- name: TouchAppPassword :execrows
-- Only moves last_used_at forward; zero rows means the app password is not
-- found (an older time still matches and changes nothing).
UPDATE app_passwords
SET last_used_at = GREATEST(COALESCE(last_used_at, @used_at), @used_at)
WHERE org_id = @org_id AND id = @id;

-- name: ListActiveAppPasswords :many
SELECT id, org_id, mailbox_id, label, key_id, secret_hash, created_at, last_used_at, revoked_at
FROM app_passwords
WHERE org_id = @org_id AND mailbox_id = ANY(@mailbox_ids::uuid[]) AND revoked_at IS NULL
ORDER BY mailbox_id, created_at, id
LIMIT @row_limit;
