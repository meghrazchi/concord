-- name: CreateDNSConnection :exec
INSERT INTO dns_provider_connections (id, org_id, domain_id, provider, zone_name, credentials_enc, status,
                                      last_error_code, last_applied_at, created_at, updated_at)
VALUES (@id, @org_id, @domain_id, @provider, @zone_name, @credentials_enc, @status,
        sqlc.narg('last_error_code'), sqlc.narg('last_applied_at'), @created_at, @created_at);

-- name: GetDNSConnection :one
SELECT id, org_id, domain_id, provider, zone_name, credentials_enc, status, last_error_code, last_applied_at,
       created_at, updated_at
FROM dns_provider_connections
WHERE org_id = @org_id AND domain_id = @domain_id;

-- name: ListDNSConnections :many
SELECT id, org_id, domain_id, provider, zone_name, credentials_enc, status, last_error_code, last_applied_at,
       created_at, updated_at
FROM dns_provider_connections
WHERE org_id = @org_id
  AND (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: UpdateDNSConnectionState :one
UPDATE dns_provider_connections
SET status = @status,
    last_error_code = sqlc.narg('last_error_code'),
    last_applied_at = COALESCE(sqlc.narg('applied_at')::timestamptz, last_applied_at),
    updated_at = @updated_at
WHERE org_id = @org_id AND domain_id = @domain_id
RETURNING id, org_id, domain_id, provider, zone_name, credentials_enc, status, last_error_code, last_applied_at,
          created_at, updated_at;

-- name: DeleteDNSConnection :execrows
DELETE FROM dns_provider_connections WHERE org_id = @org_id AND domain_id = @domain_id;
