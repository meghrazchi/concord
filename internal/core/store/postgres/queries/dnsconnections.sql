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
WHERE org_id = @org_id AND id = @id
RETURNING id, org_id, domain_id, provider, zone_name, credentials_enc, status, last_error_code, last_applied_at,
          created_at, updated_at;

-- name: DeleteDNSConnection :execrows
DELETE FROM dns_provider_connections WHERE org_id = @org_id AND domain_id = @domain_id;

-- name: AcquireDNSApplyLease :execrows
-- Takes the lease when it is free, expired or already the holder's. Zero
-- rows: another holder's lease is live.
INSERT INTO dns_apply_leases (org_id, domain_id, holder, expires_at)
VALUES (@org_id, @domain_id, @holder, @expires_at)
ON CONFLICT (org_id, domain_id) DO UPDATE
SET holder = EXCLUDED.holder, expires_at = EXCLUDED.expires_at
WHERE dns_apply_leases.expires_at <= @now::timestamptz OR dns_apply_leases.holder = EXCLUDED.holder;

-- name: ReleaseDNSApplyLease :exec
DELETE FROM dns_apply_leases WHERE org_id = @org_id AND domain_id = @domain_id AND holder = @holder;
