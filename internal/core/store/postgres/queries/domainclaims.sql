-- name: CreateDomainClaim :exec
INSERT INTO domain_claims (id, org_id, name, token, created_at, expires_at)
VALUES (@id, @org_id, @name, @token, @created_at, @expires_at);

-- name: GetDomainClaim :one
SELECT id, org_id, name, token, created_at, expires_at
FROM domain_claims
WHERE org_id = @org_id AND id = @id;

-- name: GetDomainClaimByName :one
SELECT id, org_id, name, token, created_at, expires_at
FROM domain_claims
WHERE org_id = @org_id AND name = @name::citext;

-- name: DeleteDomainClaim :execrows
DELETE FROM domain_claims WHERE org_id = @org_id AND id = @id;

-- name: ExpireDomainClaims :one
-- Cross-tenant through the SECURITY DEFINER function (the release job).
SELECT concord_expire_domain_claims(@now::timestamptz, @row_limit::bigint)::bigint AS expired;

-- name: CreateDomainDispute :exec
INSERT INTO domain_disputes (id, org_id, name, contact, token, status, created_at)
VALUES (@id, @org_id, @name, @contact, @token, 'open', @created_at);

-- name: GetOpenDomainDisputeByName :one
SELECT id, org_id, name, contact, token, status, created_at, resolved_at, resolved_by, resolution_reason, resolution_ticket
FROM domain_disputes
WHERE org_id = @org_id AND name = @name::citext AND status = 'open';

-- name: CountOpenDomainDisputes :one
SELECT count(*)::bigint FROM domain_disputes WHERE org_id = @org_id AND status = 'open';

-- name: ResolveDomainDispute :one
UPDATE domain_disputes
SET status = @status::text, resolved_at = @resolved_at::timestamptz, resolved_by = @resolved_by::text,
    resolution_reason = @reason::text, resolution_ticket = @ticket::text
WHERE org_id = @org_id AND id = @id AND status = 'open'
RETURNING id, org_id, name, contact, token, status, created_at, resolved_at, resolved_by, resolution_reason, resolution_ticket;

-- name: GetDomainDispute :one
-- Cross-tenant through the SECURITY DEFINER function (the staff console).
SELECT id, org_id, name, contact, token, status, created_at, resolved_at, resolved_by, resolution_reason, resolution_ticket
FROM concord_get_domain_dispute(@id::uuid);

-- name: ListDomainDisputes :many
-- Cross-tenant through the SECURITY DEFINER function (the staff console).
SELECT id, org_id, name, contact, token, status, created_at, resolved_at, resolved_by, resolution_reason, resolution_ticket
FROM concord_list_domain_disputes(@status::text, @after_created::timestamptz, @after_id::uuid, @row_limit::bigint)
ORDER BY created_at, id
LIMIT @row_limit::bigint;
