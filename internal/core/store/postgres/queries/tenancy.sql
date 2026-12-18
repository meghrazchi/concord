-- Transaction context. Both settings are transaction-local (is_local =
-- true), so nothing leaks to the next user of the pooled connection. An
-- empty org_id leaves current_app_org_id() NULL: no tenant row is visible.

-- name: SetTenant :exec
SELECT
    set_config('app.current_org_id', @org_id::text, true),
    set_config('statement_timeout', @statement_timeout::text, true);

-- name: CreateOrganization :exec
INSERT INTO organizations (id, slug, name, trust_tier, daily_send_quota, plan, created_at)
VALUES (@id, @slug, @name, @trust_tier, @daily_send_quota, @plan, @created_at);

-- name: GetOrganization :one
SELECT id, slug, name, trust_tier, daily_send_quota, plan, created_at, tx_body_purge_days::bigint AS tx_body_purge_days,
       suspended_at, suspension_code, trust_tier_before_suspension, deleted_at
FROM organizations
WHERE id = @id;

-- name: OrganizationExists :one
SELECT EXISTS (SELECT 1 FROM organizations WHERE id = @id);
