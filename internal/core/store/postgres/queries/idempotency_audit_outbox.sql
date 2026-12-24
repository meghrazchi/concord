-- name: ReserveIdempotencyKey :one
-- Inserts a reservation or takes over an expired record atomically; no row
-- means a live record holds the key.
INSERT INTO idempotency_keys (org_id, operation, idem_key, request_hash, state, created_at, expires_at)
VALUES (@org_id, @operation, @idem_key, @request_hash, 'in_progress', @reserved_at, @expires_at)
ON CONFLICT (org_id, operation, idem_key) DO UPDATE
SET request_hash = EXCLUDED.request_hash,
    state = 'in_progress',
    resource_id = NULL,
    response = NULL,
    created_at = EXCLUDED.created_at,
    expires_at = EXCLUDED.expires_at
WHERE idempotency_keys.expires_at <= EXCLUDED.created_at
RETURNING org_id, operation, idem_key, request_hash, state, resource_id, response, created_at, expires_at;

-- name: GetIdempotencyKey :one
SELECT org_id, operation, idem_key, request_hash, state, resource_id, response, created_at, expires_at
FROM idempotency_keys
WHERE org_id = @org_id AND operation = @operation AND idem_key = @idem_key;

-- name: CompleteIdempotencyKey :execrows
UPDATE idempotency_keys
SET state = 'completed', resource_id = @resource_id, response = @response, expires_at = @expires_at
WHERE org_id = @org_id AND operation = @operation AND idem_key = @idem_key
  AND request_hash = @request_hash AND created_at = @created_at
  AND state = 'in_progress' AND expires_at > @completed_at::timestamptz;

-- name: ReleaseIdempotencyKey :execrows
DELETE FROM idempotency_keys
WHERE org_id = @org_id AND operation = @operation AND idem_key = @idem_key
  AND request_hash = @request_hash AND created_at = @created_at
  AND state = 'in_progress';

-- name: AppendAudit :exec
INSERT INTO audit_logs (
    id, org_id, actor_type, actor_id, action, tool_name, args_sha256, result_reason, duration_ns,
    request_id, occurred_at)
VALUES (
    @id, @org_id, @actor_type, @actor_id, @action, @tool_name, @args_sha256, @result_reason, @duration_ns,
    @request_id, @occurred_at);

-- name: ListAudit :many
SELECT id, org_id, actor_type, actor_id, action, tool_name, args_sha256, result_reason, duration_ns,
       request_id, occurred_at
FROM audit_logs
WHERE org_id = @org_id
  AND (@actor_type::text = '' OR actor_type = @actor_type::text)
  AND (@actor_id::text = '' OR actor_id = @actor_id::text)
  AND (@action::text = '' OR action = @action::text
       OR (right(@action::text, 1) = '.' AND starts_with(action, @action::text)))
  AND occurred_at >= @occurred_from::timestamptz AND occurred_at < @occurred_to::timestamptz
  AND (occurred_at, id) < (@before_occurred_at::timestamptz, @before_id::uuid)
ORDER BY occurred_at DESC, id DESC
LIMIT @row_limit;

-- name: ListPlatformAudit :many
-- Cross-tenant through the SECURITY DEFINER function (the staff audit view).
SELECT id, org_id, actor_type, actor_id, action, tool_name, args_sha256, result_reason, duration_ns,
       request_id, occurred_at
FROM concord_list_platform_audit(
    sqlc.narg('org_id')::uuid, @actor_type::text, @actor_id::text, @action::text,
    @occurred_from::timestamptz, @occurred_to::timestamptz,
    @before_occurred_at::timestamptz, @before_id::uuid, @row_limit::bigint)
ORDER BY occurred_at DESC, id DESC
LIMIT @row_limit::bigint;

-- name: EnqueueOutbox :exec
INSERT INTO outbox_messages (message_id, org_id, stream, nats_subject, nats_msg_id, created_at)
VALUES (@message_id, @org_id, @stream, @nats_subject, @nats_msg_id, @created_at);

-- name: ClaimOutbox :many
-- Cross-tenant through the SECURITY DEFINER function (the relay).
SELECT message_id, org_id, stream, attempts, lease_until, created_at
FROM concord_claim_outbox(@claimed_at::timestamptz, @lease_until::timestamptz, @row_limit::bigint)
ORDER BY created_at, message_id
LIMIT @row_limit::bigint;

-- name: AckOutbox :execrows
DELETE FROM outbox_messages WHERE org_id = @org_id AND message_id = @message_id;

-- name: PutBlob :execrows
INSERT INTO message_blobs (org_id, blob_key, content, size_bytes, created_at)
VALUES (@org_id, @blob_key, @content, @size_bytes, @created_at)
ON CONFLICT (org_id, blob_key) DO NOTHING;

-- name: GetBlob :one
SELECT content FROM message_blobs WHERE org_id = @org_id AND blob_key = @blob_key;

-- name: DeleteBlob :execrows
DELETE FROM message_blobs WHERE org_id = @org_id AND blob_key = @blob_key;
