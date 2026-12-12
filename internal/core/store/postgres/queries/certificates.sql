-- name: WantCertificate :execrows
-- The composite foreign key pins the domain to the tenant; a host wanted by
-- another domain is left alone and reported by the caller as a conflict.
INSERT INTO domain_certificates (host, org_id, domain_id, purpose, created_at)
VALUES (@host, @org_id, @domain_id, @purpose, @created_at)
ON CONFLICT (host) DO NOTHING;

-- name: GetCertificate :one
SELECT host, org_id, domain_id, purpose, chain_pem, key_enc, not_before, not_after, issued_at,
       lease_id, lease_until, failures, next_attempt_at, last_failure, created_at
FROM domain_certificates
WHERE org_id = @org_id AND host = @host;

-- name: ListCertificates :many
SELECT host, org_id, domain_id, purpose, chain_pem, key_enc, not_before, not_after, issued_at,
       lease_id, lease_until, failures, next_attempt_at, last_failure, created_at
FROM domain_certificates
WHERE org_id = @org_id AND domain_id = @domain_id
ORDER BY host
LIMIT 16;

-- name: LeaseCertificate :execrows
UPDATE domain_certificates
SET lease_id = @lease_id, lease_until = @lease_until
WHERE org_id = @org_id AND host = @host
  AND (lease_id IS NULL OR lease_until <= @now::timestamptz);

-- name: SaveCertificate :execrows
UPDATE domain_certificates
SET chain_pem = @chain_pem, key_enc = @key_enc, not_before = @not_before, not_after = @not_after,
    issued_at = @issued_at, lease_id = NULL, lease_until = NULL,
    failures = 0, next_attempt_at = NULL, last_failure = NULL
WHERE org_id = @org_id AND host = @host AND lease_id = @lease_id AND lease_until > @now::timestamptz;

-- name: FailCertificate :execrows
UPDATE domain_certificates
SET failures = failures + 1, last_failure = @last_failure, next_attempt_at = @next_attempt_at,
    lease_id = NULL, lease_until = NULL
WHERE org_id = @org_id AND host = @host AND lease_id = @lease_id;

-- name: DeleteCertificate :exec
DELETE FROM domain_certificates WHERE org_id = @org_id AND host = @host;

-- name: ListCertificateWork :many
-- Cross-tenant through the SECURITY DEFINER function (the edge reconciler).
SELECT host, org_id, not_after
FROM concord_certificate_work(@now::timestamptz, @renew_before::timestamptz, @row_limit::bigint)
LIMIT @row_limit::bigint;

-- name: CertificateExists :one
SELECT EXISTS (SELECT 1 FROM domain_certificates WHERE org_id = @org_id AND host = @host);
