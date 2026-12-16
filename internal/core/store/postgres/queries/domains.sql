-- name: CreateDomain :exec
INSERT INTO domains (id, org_id, name, status, verify_token, dkim_selector, dkim_mode, ownership_inherited, created_at)
VALUES (@id, @org_id, @name, @status, @verify_token, @dkim_selector, @dkim_mode, @ownership_inherited, @created_at);

-- name: GetDomain :one
SELECT id, org_id, name, status, verify_token, dkim_selector, created_at, verified_at,
       next_check_at, last_checked_at, check_failures, dkim_mode, tracking_enabled, tracking_certificate_ready, bimi_logo_url, bimi_certificate_url,
       ownership_inherited, ownership_missing_since, paused_reason
FROM domains
WHERE org_id = @org_id AND id = @id;

-- name: LockDomain :one
-- FOR NO KEY UPDATE conflicts with every UPDATE of the row (status, schedule)
-- but not with the FOR KEY SHARE that dns_checks and dkim_keys inserts take.
SELECT id, org_id, name, status, verify_token, dkim_selector, created_at, verified_at,
       next_check_at, last_checked_at, check_failures, dkim_mode, tracking_enabled, tracking_certificate_ready, bimi_logo_url, bimi_certificate_url,
       ownership_inherited, ownership_missing_since, paused_reason
FROM domains
WHERE org_id = @org_id AND id = @id
FOR NO KEY UPDATE;

-- name: GetDomainByName :one
SELECT id, org_id, name, status, verify_token, dkim_selector, created_at, verified_at,
       next_check_at, last_checked_at, check_failures, dkim_mode, tracking_enabled, tracking_certificate_ready, bimi_logo_url, bimi_certificate_url,
       ownership_inherited, ownership_missing_since, paused_reason
FROM domains
WHERE org_id = @org_id AND name = @name::citext;

-- name: LookupDomainByName :one
-- Cross-tenant through the SECURITY DEFINER function (the MTA-STS host).
SELECT id, org_id, name, status, verify_token, dkim_selector, created_at, verified_at,
       next_check_at, last_checked_at, check_failures
FROM concord_domain_by_name(@name::text);

-- name: DomainExists :one
SELECT EXISTS (SELECT 1 FROM domains WHERE org_id = @org_id AND id = @id);

-- name: ListDomains :many
SELECT id, org_id, name, status, verify_token, dkim_selector, created_at, verified_at,
       next_check_at, last_checked_at, check_failures, dkim_mode, tracking_enabled, tracking_certificate_ready, bimi_logo_url, bimi_certificate_url,
       ownership_inherited, ownership_missing_since, paused_reason
FROM domains
WHERE org_id = @org_id
  AND (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: UpdateDomainStatus :one
UPDATE domains
SET status = @status::text,
    paused_reason = CASE WHEN @status::text = 'paused' THEN paused_reason ELSE '' END,
    verified_at = CASE WHEN @status::text = 'active' AND verified_at IS NULL THEN @changed_at::timestamptz ELSE verified_at END
WHERE org_id = @org_id AND id = @id
RETURNING id, org_id, name, status, verify_token, dkim_selector, created_at, verified_at,
          next_check_at, last_checked_at, check_failures, dkim_mode, tracking_enabled, tracking_certificate_ready, bimi_logo_url, bimi_certificate_url,
       ownership_inherited, ownership_missing_since, paused_reason;

-- name: SetDomainDKIMMode :one
UPDATE domains
SET dkim_mode = @dkim_mode::text
WHERE org_id = @org_id AND id = @id
RETURNING id, org_id, name, status, verify_token, dkim_selector, created_at, verified_at,
          next_check_at, last_checked_at, check_failures, dkim_mode, tracking_enabled, tracking_certificate_ready, bimi_logo_url, bimi_certificate_url,
       ownership_inherited, ownership_missing_since, paused_reason;

-- name: SetDomainTrackingEnabled :one
UPDATE domains
SET tracking_enabled = @tracking_enabled::boolean
WHERE org_id = @org_id AND id = @id
RETURNING id, org_id, name, status, verify_token, dkim_selector, created_at, verified_at,
          next_check_at, last_checked_at, check_failures, dkim_mode, tracking_enabled, tracking_certificate_ready, bimi_logo_url, bimi_certificate_url,
       ownership_inherited, ownership_missing_since, paused_reason;

-- name: SetDomainBIMI :one
UPDATE domains
SET bimi_logo_url = @bimi_logo_url::text,
    bimi_certificate_url = @bimi_certificate_url::text
WHERE org_id = @org_id AND id = @id
RETURNING id, org_id, name, status, verify_token, dkim_selector, created_at, verified_at,
          next_check_at, last_checked_at, check_failures, dkim_mode, tracking_enabled, tracking_certificate_ready, bimi_logo_url, bimi_certificate_url,
       ownership_inherited, ownership_missing_since, paused_reason;

-- name: SetDomainTrackingCertificateReady :one
UPDATE domains
SET tracking_certificate_ready = @tracking_certificate_ready::boolean
WHERE org_id = @org_id AND id = @id
RETURNING id, org_id, name, status, verify_token, dkim_selector, created_at, verified_at,
          next_check_at, last_checked_at, check_failures, dkim_mode, tracking_enabled, tracking_certificate_ready, bimi_logo_url, bimi_certificate_url,
       ownership_inherited, ownership_missing_since, paused_reason;

-- name: DeleteDNSChecks :exec
DELETE FROM dns_checks WHERE org_id = @org_id AND domain_id = @domain_id;

-- name: InsertDNSCheck :batchexec
INSERT INTO dns_checks (
    org_id, domain_id, position, purpose, record_type, name, value, priority, ttl, required,
    status, observed, fix, checked_at)
VALUES (
    @org_id, @domain_id, @position, @purpose, @record_type, @name, @value, @priority, @ttl, @required,
    @status, @observed, @fix, sqlc.narg('checked_at'));

-- name: ListDNSChecks :many
SELECT purpose, record_type, name, value, priority, ttl, required, status, observed, fix, checked_at
FROM dns_checks
WHERE org_id = @org_id AND domain_id = @domain_id
ORDER BY position
LIMIT 1000;

-- name: PutDKIMKey :exec
INSERT INTO dkim_keys (
    org_id, domain_id, selector, algorithm, public_key, private_key_sealed, status, created_at,
    activated_at, pending_verified_at, retired_at, erased_at)
VALUES (
    @org_id, @domain_id, @selector, @algorithm, @public_key, sqlc.narg('private_key_sealed'), @status, @created_at,
    sqlc.narg('activated_at'), sqlc.narg('pending_verified_at'), sqlc.narg('retired_at'), sqlc.narg('erased_at'))
ON CONFLICT (org_id, domain_id, selector, algorithm) DO UPDATE
SET public_key = EXCLUDED.public_key,
    private_key_sealed = EXCLUDED.private_key_sealed,
    status = EXCLUDED.status,
    created_at = EXCLUDED.created_at,
    activated_at = EXCLUDED.activated_at,
    pending_verified_at = EXCLUDED.pending_verified_at,
    retired_at = EXCLUDED.retired_at,
    erased_at = EXCLUDED.erased_at;

-- name: ListDKIMKeys :many
SELECT org_id, domain_id, selector, algorithm, public_key, private_key_sealed, status, created_at,
       activated_at, pending_verified_at, retired_at, erased_at
FROM dkim_keys
WHERE org_id = @org_id AND domain_id = @domain_id
ORDER BY created_at, selector COLLATE "C", algorithm COLLATE "C"
LIMIT 1000;

-- name: ListDKIMRotationDue :many
-- Cross-tenant through the SECURITY DEFINER function (the DKIM rotator).
SELECT id, org_id
FROM concord_dkim_rotation_due(
    @active_before::timestamptz, @retired_before::timestamptz, @after_id::uuid, @row_limit::bigint)
ORDER BY id
LIMIT @row_limit::bigint;

-- name: ClaimDomainChecks :many
-- Cross-tenant through the SECURITY DEFINER function (the DNS reconciler).
SELECT id, org_id, name, status, verify_token, dkim_selector, created_at, verified_at,
       next_check_at, last_checked_at, check_failures
FROM concord_claim_domain_checks(
    @claimed_at::timestamptz, @lease_until::timestamptz, @pending_since::timestamptz, @row_limit::bigint)
ORDER BY last_checked_at NULLS FIRST, id
LIMIT @row_limit::bigint;

-- name: ScheduleDomainCheck :execrows
UPDATE domains
SET last_checked_at = @checked_at::timestamptz,
    next_check_at = @next_check_at::timestamptz,
    check_failures = @failures::bigint
WHERE org_id = @org_id AND id = @id AND next_check_at = @claim::timestamptz;

-- name: DeleteDomain :execrows
-- Child rows go with it through ON DELETE CASCADE.
DELETE FROM domains WHERE org_id = @org_id AND id = @id;

-- name: SetOwnershipMissingSince :one
UPDATE domains
SET ownership_missing_since = sqlc.narg('missing_since')::timestamptz
WHERE org_id = @org_id AND id = @id
RETURNING id, org_id, name, status, verify_token, dkim_selector, created_at, verified_at,
          next_check_at, last_checked_at, check_failures, dkim_mode, tracking_enabled, tracking_certificate_ready, bimi_logo_url, bimi_certificate_url,
          ownership_inherited, ownership_missing_since, paused_reason;

-- name: PauseDomain :one
UPDATE domains
SET status = 'paused', paused_reason = @paused_reason::text
WHERE org_id = @org_id AND id = @id
RETURNING id, org_id, name, status, verify_token, dkim_selector, created_at, verified_at,
          next_check_at, last_checked_at, check_failures, dkim_mode, tracking_enabled, tracking_certificate_ready, bimi_logo_url, bimi_certificate_url,
          ownership_inherited, ownership_missing_since, paused_reason;

-- name: ListUnverifiedDomains :many
-- Cross-tenant through the SECURITY DEFINER function (the release job).
SELECT u.org_id::uuid AS org_id, u.id::uuid AS id
FROM concord_unverified_domains(@cutoff::timestamptz, @row_limit::bigint) AS u
LIMIT @row_limit::bigint;
