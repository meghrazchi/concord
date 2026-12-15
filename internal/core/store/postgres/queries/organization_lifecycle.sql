-- Organization lifecycle (migration 00027). Every statement returns the
-- row it changed in the same shape as GetOrganization.

-- name: UpdateOrganization :one
UPDATE organizations
SET name = COALESCE(sqlc.narg('name')::text, name),
    tx_body_purge_days = COALESCE(sqlc.narg('tx_body_purge_days')::smallint, tx_body_purge_days)
WHERE id = @id
RETURNING id, slug, name, trust_tier, daily_send_quota, plan, created_at, tx_body_purge_days::bigint AS tx_body_purge_days,
          suspended_at, suspension_code, trust_tier_before_suspension, deleted_at;

-- name: SuspendOrganization :one
-- The right-hand sides read the row as it was, so the tier is remembered
-- before it becomes 'suspended', and a second suspension changes nothing.
UPDATE organizations
SET trust_tier_before_suspension = CASE WHEN trust_tier <> 'suspended' THEN trust_tier ELSE trust_tier_before_suspension END,
    trust_tier = 'suspended',
    suspended_at = COALESCE(suspended_at, @at::timestamptz),
    suspension_code = CASE WHEN suspended_at IS NULL THEN @code::text ELSE suspension_code END
WHERE id = @id
RETURNING id, slug, name, trust_tier, daily_send_quota, plan, created_at, tx_body_purge_days::bigint AS tx_body_purge_days,
          suspended_at, suspension_code, trust_tier_before_suspension, deleted_at;

-- name: ResumeOrganization :one
-- A pending deletion keeps the organization locked.
UPDATE organizations
SET trust_tier = CASE WHEN trust_tier = 'suspended' AND deleted_at IS NULL
                      THEN COALESCE(trust_tier_before_suspension, 'probation') ELSE trust_tier END,
    trust_tier_before_suspension = CASE WHEN trust_tier = 'suspended' AND deleted_at IS NULL
                                        THEN NULL ELSE trust_tier_before_suspension END,
    suspended_at = NULL,
    suspension_code = NULL
WHERE id = @id
RETURNING id, slug, name, trust_tier, daily_send_quota, plan, created_at, tx_body_purge_days::bigint AS tx_body_purge_days,
          suspended_at, suspension_code, trust_tier_before_suspension, deleted_at;

-- name: MarkOrganizationDeleted :one
-- The first request's time stays, so repeating it never extends the grace
-- period.
UPDATE organizations
SET trust_tier_before_suspension = CASE WHEN trust_tier <> 'suspended' THEN trust_tier ELSE trust_tier_before_suspension END,
    trust_tier = 'suspended',
    deleted_at = COALESCE(deleted_at, @at::timestamptz)
WHERE id = @id
RETURNING id, slug, name, trust_tier, daily_send_quota, plan, created_at, tx_body_purge_days::bigint AS tx_body_purge_days,
          suspended_at, suspension_code, trust_tier_before_suspension, deleted_at;

-- name: RestoreOrganization :one
-- A staff suspension keeps the organization locked.
UPDATE organizations
SET trust_tier = CASE WHEN trust_tier = 'suspended' AND suspended_at IS NULL
                      THEN COALESCE(trust_tier_before_suspension, 'probation') ELSE trust_tier END,
    trust_tier_before_suspension = CASE WHEN trust_tier = 'suspended' AND suspended_at IS NULL
                                        THEN NULL ELSE trust_tier_before_suspension END,
    deleted_at = NULL
WHERE id = @id
RETURNING id, slug, name, trust_tier, daily_send_quota, plan, created_at, tx_body_purge_days::bigint AS tx_body_purge_days,
          suspended_at, suspension_code, trust_tier_before_suspension, deleted_at;

-- name: ListPurgeableOrganizations :many
-- Cross-tenant through the SECURITY DEFINER function (the purge job).
SELECT p.org_id::uuid AS org_id
FROM concord_list_purgeable_organizations(@deleted_before::timestamptz, @row_limit::bigint) AS p
LIMIT @row_limit::bigint;

-- name: ListOrganizationBodies :many
SELECT id, stream, blob_key
FROM messages
WHERE org_id = @org_id AND blob_key IS NOT NULL
ORDER BY id
LIMIT @row_limit::bigint;

-- name: PurgeOrganization :one
SELECT concord_purge_and_record_organization(@org_id::uuid, @deleted_before::timestamptz)::boolean AS purged;

-- name: ListPurgedOrganizations :many
-- Cross-tenant through the SECURITY DEFINER function (the inbox cleanup).
SELECT p.organization_id::uuid AS organization_id
FROM concord_list_purged_organizations(@row_limit::bigint) AS p
LIMIT @row_limit::bigint;

-- name: CompleteOrganizationCleanup :one
SELECT concord_complete_organization_cleanup(@org_id::uuid)::boolean AS completed;

-- name: SetOrganizationPlan :one
UPDATE organizations
SET plan = @plan::text
WHERE id = @id
RETURNING id, slug, name, trust_tier, daily_send_quota, plan, created_at, tx_body_purge_days::bigint AS tx_body_purge_days,
          suspended_at, suspension_code, trust_tier_before_suspension, deleted_at;
