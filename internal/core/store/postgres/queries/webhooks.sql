-- name: CreateWebhookEndpoint :exec
INSERT INTO webhook_endpoints (id, org_id, url, events, signing_secret_enc, is_active, disabled_reason, failing_since, created_at)
VALUES (@id, @org_id, @url, @events, @signing_secret_enc, @is_active, sqlc.narg('disabled_reason'),
        sqlc.narg('failing_since'), @created_at);

-- name: GetWebhookEndpoint :one
SELECT id, org_id, url, events, signing_secret_enc, is_active, disabled_reason, failing_since, created_at
FROM webhook_endpoints
WHERE org_id = @org_id AND id = @id;

-- name: ListWebhookEndpoints :many
SELECT id, org_id, url, events, signing_secret_enc, is_active, disabled_reason, failing_since, created_at
FROM webhook_endpoints
WHERE org_id = @org_id
  AND (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: LockOrgWebhookEndpoints :exec
-- Serializes endpoint creates of one organization until the transaction
-- ends, so the count before an insert cannot go stale (the limit of
-- ports.MaxWebhookEndpoints). A hash collision only serializes the creates
-- of two organizations.
SELECT pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended(@lock_key::text, 0));

-- name: CountWebhookEndpoints :one
SELECT count(*) FROM webhook_endpoints WHERE org_id = @org_id;

-- name: CountWebhookEndpointsByID :one
SELECT count(*) FROM webhook_endpoints WHERE org_id = @org_id AND id = ANY (@ids::uuid[]);

-- name: ListSubscribedWebhookEndpoints :many
-- FOR KEY SHARE: a concurrent DELETE of a listed endpoint waits until the
-- fan-out's transaction ends, so its deliveries cannot lose their endpoint
-- between this list and the insert (health updates are not blocked).
SELECT id, org_id, url, events, signing_secret_enc, is_active, disabled_reason, failing_since, created_at
FROM webhook_endpoints
WHERE org_id = @org_id AND is_active AND events && @types::text[]
ORDER BY created_at, id
LIMIT @row_limit
FOR KEY SHARE;

-- name: DeleteWebhookEndpoint :execrows
DELETE FROM webhook_endpoints WHERE org_id = @org_id AND id = @id;

-- name: RecordWebhookEndpointHealth :one
-- Success clears the failure run; a failure starts it (once) and disables
-- the endpoint when the run has lasted disable_after.
WITH run AS (
    SELECT e.id,
           CASE WHEN sqlc.arg(ok)::boolean THEN NULL
                ELSE COALESCE(e.failing_since, sqlc.arg(at)::timestamptz) END AS since,
           e.is_active
               AND NOT sqlc.arg(ok)::boolean
               AND sqlc.arg(at)::timestamptz - COALESCE(e.failing_since, sqlc.arg(at)::timestamptz) >= sqlc.arg(disable_after)::interval
               AS disable
    FROM webhook_endpoints AS e
    WHERE e.org_id = sqlc.arg(org_id) AND e.id = sqlc.arg(id)
)
UPDATE webhook_endpoints AS e
SET failing_since = run.since,
    is_active = e.is_active AND NOT run.disable,
    disabled_reason = CASE WHEN run.disable THEN sqlc.arg(reason)::text ELSE e.disabled_reason END
FROM run
WHERE e.org_id = sqlc.arg(org_id) AND e.id = run.id
RETURNING e.id, e.org_id, e.url, e.events, e.signing_secret_enc, e.is_active, e.disabled_reason, e.failing_since, e.created_at;

-- name: EnableWebhookEndpoint :one
UPDATE webhook_endpoints
SET is_active = true, disabled_reason = NULL, failing_since = NULL
WHERE org_id = @org_id AND id = @id
RETURNING id, org_id, url, events, signing_secret_enc, is_active, disabled_reason, failing_since, created_at;

-- name: InsertWebhookDelivery :batchexec
INSERT INTO webhook_deliveries (id, org_id, endpoint_id, event_id, event_type, payload_json, status, next_retry_at, created_at)
VALUES (@id, @org_id, @endpoint_id, @event_id, @event_type, @payload_json, 'pending', @next_retry_at, @created_at);

-- name: GetWebhookDelivery :one
SELECT id, org_id, endpoint_id, event_id, event_type, payload_json, status, attempts, last_http_code, next_retry_at, created_at
FROM webhook_deliveries
WHERE org_id = @org_id AND id = @id;

-- name: ListWebhookDeliveries :many
SELECT id, org_id, endpoint_id, event_id, event_type, payload_json, status, attempts, last_http_code, next_retry_at, created_at
FROM webhook_deliveries
WHERE org_id = @org_id AND endpoint_id = @endpoint_id
  AND (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: ClaimWebhookDeliveries :many
-- Cross-tenant through the SECURITY DEFINER function (the dispatcher).
SELECT id, org_id, endpoint_id, event_id, event_type, payload_json, status, attempts, last_http_code, next_retry_at, created_at
FROM concord_claim_webhook_deliveries(@claimed_at::timestamptz, @lease_until::timestamptz, @row_limit::bigint)
ORDER BY next_retry_at, id
LIMIT @row_limit::bigint;

-- name: CompleteWebhookDelivery :one
-- Fenced by the claim: a dispatcher whose lease expired and whose delivery
-- was claimed again (attempts moved on) or completed matches no row.
UPDATE webhook_deliveries
SET status = @status, last_http_code = sqlc.narg('last_http_code'), next_retry_at = sqlc.narg('next_retry_at')
WHERE org_id = @org_id AND id = @id AND attempts = @attempts AND status IN ('pending', 'retrying')
RETURNING id, org_id, endpoint_id, event_id, event_type, payload_json, status, attempts, last_http_code, next_retry_at, created_at;
