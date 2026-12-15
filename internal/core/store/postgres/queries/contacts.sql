-- name: UpsertContact :one
-- The conflict target is the address of the tenant. An existing contact keeps
-- its ID, status, confirmation and creation time; the caller recognizes a
-- created contact by the returned ID being the one it proposed.
INSERT INTO contacts (id, org_id, email, attributes, timezone, status, consent_source, consent_at, consent_ip,
                      double_opt_in_at, created_at, updated_at)
VALUES (@id, @org_id, @email, @attributes, sqlc.narg('timezone'), @status, @consent_source, @consent_at,
        sqlc.narg('consent_ip')::text::inet, sqlc.narg('double_opt_in_at'), @at, @at)
ON CONFLICT (org_id, email) DO UPDATE
SET attributes = EXCLUDED.attributes, timezone = EXCLUDED.timezone, consent_source = EXCLUDED.consent_source,
    consent_at = EXCLUDED.consent_at, consent_ip = EXCLUDED.consent_ip, updated_at = EXCLUDED.updated_at
RETURNING id, org_id, email, attributes, timezone, status, consent_source, consent_at,
          COALESCE(host(consent_ip), '')::text AS consent_ip, double_opt_in_at, created_at, updated_at;

-- name: GetContact :one
SELECT id, org_id, email, attributes, timezone, status, consent_source, consent_at,
       COALESCE(host(consent_ip), '')::text AS consent_ip, double_opt_in_at, created_at, updated_at
FROM contacts
WHERE org_id = @org_id AND id = @id;

-- name: FindContactByEmail :one
SELECT id, org_id, email, attributes, timezone, status, consent_source, consent_at,
       COALESCE(host(consent_ip), '')::text AS consent_ip, double_opt_in_at, created_at, updated_at
FROM contacts
WHERE org_id = @org_id AND email = @email;

-- name: SetContactStatus :one
-- Conditional on the statuses the move may start from (the transition rules
-- of the model), so concurrent changes never skip one.
UPDATE contacts
SET status = @to_status, updated_at = @at,
    double_opt_in_at = COALESCE(sqlc.narg('confirmed_at'), double_opt_in_at),
    consent_source = COALESCE(sqlc.narg('consent_source'), consent_source),
    consent_at = COALESCE(sqlc.narg('consent_at'), consent_at),
    consent_ip = CASE WHEN sqlc.narg('consent_source')::text IS NULL THEN consent_ip
                      ELSE sqlc.narg('consent_ip')::text::inet END
WHERE org_id = @org_id AND id = @id AND status = ANY(@from_statuses::text[])
RETURNING id, org_id, email, attributes, timezone, status, consent_source, consent_at,
          COALESCE(host(consent_ip), '')::text AS consent_ip, double_opt_in_at, created_at, updated_at;

-- name: SetContactStatusByEmail :execrows
UPDATE contacts
SET status = @to_status, updated_at = @at
WHERE org_id = @org_id AND email = @email AND status <> @to_status AND status = ANY(@from_statuses::text[]);

-- name: DeleteContact :execrows
DELETE FROM contacts WHERE org_id = @org_id AND id = @id;

-- name: DeleteContactByEmail :execrows
DELETE FROM contacts WHERE org_id = @org_id AND email = @email;

-- name: InsertAudience :exec
INSERT INTO audiences (id, org_id, name, kind, filter_json, created_at, updated_at)
VALUES (@id, @org_id, @name, @kind, sqlc.narg('filter_json'), @created_at, @updated_at);

-- name: GetAudience :one
SELECT id, org_id, name, kind, filter_json, created_at, updated_at
FROM audiences
WHERE org_id = @org_id AND id = @id;

-- name: UpdateAudience :one
UPDATE audiences
SET name = @name, filter_json = sqlc.narg('filter_json'), updated_at = @updated_at
WHERE org_id = @org_id AND id = @id
RETURNING id, org_id, name, kind, filter_json, created_at, updated_at;

-- name: ListAudiences :many
SELECT id, org_id, name, kind, filter_json, created_at, updated_at
FROM audiences
WHERE org_id = @org_id AND (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY created_at DESC, id DESC
LIMIT @row_limit::int;

-- name: DeleteAudience :execrows
DELETE FROM audiences WHERE org_id = @org_id AND id = @id;

-- name: CountContactsAmong :one
SELECT count(*) FROM contacts WHERE org_id = @org_id AND id = ANY(@contact_ids::uuid[]);

-- name: AddAudienceMembers :execrows
-- Existing members are skipped; the contacts are the tenant's own.
INSERT INTO audience_members (org_id, audience_id, contact_id, created_at)
SELECT c.org_id, @audience_id, c.id, @at
FROM contacts AS c
WHERE c.org_id = @org_id AND c.id = ANY(@contact_ids::uuid[])
ON CONFLICT (audience_id, contact_id) DO NOTHING;

-- name: RemoveAudienceMembers :execrows
DELETE FROM audience_members
WHERE org_id = @org_id AND audience_id = @audience_id AND contact_id = ANY(@contact_ids::uuid[]);

-- name: InsertImportJob :exec
INSERT INTO contact_import_jobs (id, org_id, status, provenance, blob_key, size_bytes, lease_until, created_at)
VALUES (@id, @org_id, 'queued', @provenance, @blob_key, @size_bytes, @created_at, @created_at);

-- name: GetImportJob :one
SELECT id, org_id, status, provenance, blob_key, size_bytes, attempts, lease_until, total_rows, created_count,
       updated_count, duplicate_count, invalid_count, suppressed_count, errors_json, failure_code,
       created_at, started_at, finished_at
FROM contact_import_jobs
WHERE org_id = @org_id AND id = @id;

-- name: ClaimImportJobs :many
-- Cross-tenant through the SECURITY DEFINER function (the import runner).
SELECT id, org_id, status, provenance, blob_key, size_bytes, attempts, lease_until, total_rows, created_count,
       updated_count, duplicate_count, invalid_count, suppressed_count, errors_json, failure_code,
       created_at, started_at, finished_at
FROM concord_claim_contact_imports(@claimed_at::timestamptz, @lease_until::timestamptz, @row_limit::bigint)
ORDER BY lease_until, id
LIMIT @row_limit::bigint;

-- name: SaveImportJob :execrows
-- Fenced by the claim: a runner whose lease expired and whose job was claimed
-- again (attempts moved on) or finished matches no row.
UPDATE contact_import_jobs
SET status = @status, lease_until = @lease_until, total_rows = @total_rows, created_count = @created_count,
    updated_count = @updated_count, duplicate_count = @duplicate_count, invalid_count = @invalid_count,
    suppressed_count = @suppressed_count, errors_json = @errors_json, failure_code = sqlc.narg('failure_code'),
    finished_at = sqlc.narg('finished_at')
WHERE org_id = @org_id AND id = @id AND attempts = @attempts AND status IN ('queued', 'running');
