-- name: CreateMessage :exec
INSERT INTO messages (
    id, org_id, domain_id, credential_id, stream, source, idempotency_key, from_address,
    subject_sha256, tags, size_bytes, blob_key, tracking, created_at)
VALUES (
    @id, @org_id, sqlc.narg('domain_id'), sqlc.narg('credential_id'), @stream, sqlc.narg('source'),
    sqlc.narg('idempotency_key'), @from_address, @subject_sha256, @tags, @size_bytes, sqlc.narg('blob_key'),
    sqlc.narg('tracking'), @created_at);

-- name: InsertRecipient :batchexec
INSERT INTO message_recipients (org_id, message_id, position, email, recipient_type, status, last_smtp_code, last_event_at)
VALUES (@org_id, @message_id, @position, @email, @recipient_type, @status, sqlc.narg('last_smtp_code'), sqlc.narg('last_event_at'));

-- name: GetMessage :one
SELECT id, org_id, domain_id, credential_id, stream, source, idempotency_key, from_address,
       subject_sha256, tags, size_bytes, blob_key, created_at, body_purged_at, tracking
FROM messages
WHERE org_id = @org_id AND id = @id;

-- name: ListRecipients :many
SELECT email, recipient_type, status, last_smtp_code, last_event_at
FROM message_recipients
WHERE org_id = @org_id AND message_id = @message_id
ORDER BY position
LIMIT 10000;

-- name: MessageExists :one
SELECT EXISTS (SELECT 1 FROM messages WHERE org_id = @org_id AND id = @id);

-- name: CountMessages :one
SELECT count(*) FROM messages WHERE org_id = @org_id AND id = ANY (@ids::uuid[]);

-- name: AppendEvent :batchexec
-- Stores the event unless its ID exists and, for a stored event that moves a
-- recipient, applies it when it is not older than the recipient's last event
-- and the recipient's status is not one the new status may not replace
-- (model.RecipientStatus.Replaces: no move back to an earlier stage).
WITH ins AS (
    INSERT INTO message_events (id, org_id, message_id, event_type, recipient, smtp_code, detail, occurred_at)
    VALUES (@id, @org_id, @message_id, @event_type, @recipient, sqlc.narg('smtp_code'), @detail, @occurred_at)
    ON CONFLICT (id) DO NOTHING
    RETURNING message_id, recipient, occurred_at
)
UPDATE message_recipients AS r
SET status = @new_status::text,
    last_event_at = ins.occurred_at,
    last_smtp_code = COALESCE(sqlc.narg('smtp_code')::bigint, r.last_smtp_code)
FROM ins
WHERE @changes_status::boolean
  AND ins.recipient <> ''
  AND r.org_id = @org_id
  AND r.message_id = ins.message_id
  AND r.email = ins.recipient
  AND (r.last_event_at IS NULL OR r.last_event_at <= ins.occurred_at)
  AND NOT (r.status = ANY (@kept_statuses::text[]));

-- name: ListMessageEvents :many
SELECT id, org_id, message_id, event_type, recipient, smtp_code, detail, occurred_at
FROM message_events
WHERE org_id = @org_id
  AND message_id = @message_id
  AND (occurred_at, id) > (@after_occurred_at::timestamptz, @after_id::uuid)
ORDER BY occurred_at, id
LIMIT @row_limit;
