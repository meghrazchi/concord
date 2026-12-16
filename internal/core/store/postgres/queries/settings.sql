-- name: ListOrganizationSettings :many
SELECT org_id, key, value, updated_by, updated_at
FROM organization_settings
WHERE org_id = @org_id
ORDER BY key
LIMIT @row_limit::bigint;

-- name: PutOrganizationSetting :exec
INSERT INTO organization_settings (org_id, key, value, updated_by, updated_at)
VALUES (@org_id, @key, @value, @updated_by, @updated_at)
ON CONFLICT (org_id, key) DO UPDATE
SET value = EXCLUDED.value, updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at;

-- name: DeleteOrganizationSetting :execrows
DELETE FROM organization_settings WHERE org_id = @org_id AND key = @key;

-- name: ListSettingOverrides :many
SELECT org_id, key, value, reason, ticket, expires_at, created_by, created_at
FROM setting_overrides
WHERE org_id = @org_id
ORDER BY key
LIMIT @row_limit::bigint;

-- name: PutSettingOverride :exec
INSERT INTO setting_overrides (org_id, key, value, reason, ticket, expires_at, created_by, created_at)
VALUES (@org_id, @key, @value, @reason, @ticket, sqlc.narg('expires_at'), @created_by, @created_at)
ON CONFLICT (org_id, key) DO UPDATE
SET value = EXCLUDED.value, reason = EXCLUDED.reason, ticket = EXCLUDED.ticket, expires_at = EXCLUDED.expires_at,
    created_by = EXCLUDED.created_by, created_at = EXCLUDED.created_at;

-- name: DeleteSettingOverride :execrows
DELETE FROM setting_overrides WHERE org_id = @org_id AND key = @key;

-- name: ListPlatformSettings :many
-- The platform values through the SECURITY DEFINER function
-- (concord_app holds no grant on platform_settings).
SELECT p.key::text AS key, p.value::text AS value, p.updated_by::text AS updated_by, p.updated_at::timestamptz AS updated_at
FROM concord_list_platform_settings(@row_limit::bigint) AS p
LIMIT @row_limit::bigint;

-- name: PutPlatformSetting :exec
SELECT concord_put_platform_setting(@key::text, @value::text, @updated_by::text, @updated_at::timestamptz);

-- name: DeletePlatformSetting :one
SELECT concord_delete_platform_setting(@key::text)::boolean AS removed;
