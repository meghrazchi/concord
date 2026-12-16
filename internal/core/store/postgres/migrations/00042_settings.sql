-- Settings catalog values (PLAN.md Phase 6, ADR-032): the organization's own
-- values, the staff overrides of one organization's settings, and the
-- platform values staff set for everyone. The catalog itself (keys, types,
-- ranges, permissions) lives in code, internal/core/settings; these tables
-- only hold canonical text values by key, so adding a setting needs no
-- migration.
--
-- organization_settings and setting_overrides are tenant tables like every
-- other: org_id, forced row-level security, ON DELETE CASCADE with the
-- organization. A staff override keeps its reason, its ticket reference and
-- the staff member who made it; expires_at is optional and the catalog
-- ignores an expired row, so no job has to delete it.
--
-- platform_settings has no org_id and holds no tenant data. Like the egress
-- inventory (00017) neither concord_app nor PUBLIC holds a privilege on it;
-- concord_platform owns the three SECURITY DEFINER functions the Mail Core
-- calls (ADR-003 addendum, cross-tenant work), so the runtime role can only
-- make the changes those functions allow.
--
-- audit_logs.actor_type gains 'staff' (ADR-032: a staff override appears in
-- the organization's audit log with actor_type = staff). The old check is
-- replaced by a wider one added NOT VALID: every existing row passes it (the
-- old values are a subset), so there is nothing to validate and the large
-- audit table is not scanned under a lock.
--
-- Expand only: three new tables with their functions, and one check widened.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS organization_settings (
    org_id     uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    key        text NOT NULL CHECK (pg_catalog.octet_length(key) <= 64 AND key ~ '^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$'),
    value      text NOT NULL CHECK (pg_catalog.octet_length(value) BETWEEN 1 AND 256),
    updated_by text NOT NULL CHECK (pg_catalog.octet_length(updated_by) BETWEEN 1 AND 64),
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (org_id, key)
);

CREATE TABLE IF NOT EXISTS setting_overrides (
    org_id     uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    key        text NOT NULL CHECK (pg_catalog.octet_length(key) <= 64 AND key ~ '^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$'),
    value      text NOT NULL CHECK (pg_catalog.octet_length(value) BETWEEN 1 AND 256),
    reason     text NOT NULL CHECK (pg_catalog.octet_length(reason) BETWEEN 1 AND 2000),
    ticket     text NOT NULL CHECK (pg_catalog.octet_length(ticket) BETWEEN 1 AND 64),
    expires_at timestamptz,
    created_by text NOT NULL CHECK (pg_catalog.octet_length(created_by) BETWEEN 1 AND 64),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (org_id, key)
);

CREATE TABLE IF NOT EXISTS platform_settings (
    key        text PRIMARY KEY CHECK (pg_catalog.octet_length(key) <= 64 AND key ~ '^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$'),
    value      text NOT NULL CHECK (pg_catalog.octet_length(value) BETWEEN 1 AND 256),
    updated_by text NOT NULL CHECK (pg_catalog.octet_length(updated_by) BETWEEN 1 AND 64),
    updated_at timestamptz NOT NULL
);

-- Row-level security exactly like 00001 (the tables are created in this
-- transaction, so nothing is blocked). goose runs the whole Up section in
-- one transaction, which squawk cannot see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE organization_settings ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE organization_settings FORCE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE setting_overrides ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE setting_overrides FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON organization_settings
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY tenant_isolation ON setting_overrides
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- Privileges: only what the store needs.
REVOKE ALL ON organization_settings FROM PUBLIC;
REVOKE ALL ON setting_overrides FROM PUBLIC;
REVOKE ALL ON platform_settings FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON organization_settings TO concord_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON setting_overrides TO concord_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON platform_settings TO concord_platform;

-- The platform values, ordered by key, at most p_limit rows.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_list_platform_settings(p_limit bigint)
RETURNS TABLE (key text, value text, updated_by text, updated_at timestamptz)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT p.key, p.value, p.updated_by, p.updated_at
    FROM public.platform_settings AS p
    ORDER BY p.key
    LIMIT p_limit
$fn$;
-- +goose StatementEnd

-- Stores a platform value, or replaces the one of the same key.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_put_platform_setting(
    p_key text, p_value text, p_updated_by text, p_updated_at timestamptz)
RETURNS void
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    INSERT INTO public.platform_settings AS p (key, value, updated_by, updated_at)
    VALUES (p_key, p_value, p_updated_by, p_updated_at)
    ON CONFLICT (key) DO UPDATE SET
        value = EXCLUDED.value, updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at
$fn$;
-- +goose StatementEnd

-- Removes a platform value (the catalog default applies again); reports
-- whether there was one.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_delete_platform_setting(p_key text)
RETURNS boolean
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH removed AS (
        DELETE FROM public.platform_settings AS p WHERE p.key = p_key RETURNING 1
    )
    SELECT EXISTS (SELECT 1 FROM removed)
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_list_platform_settings(bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_put_platform_setting(text, text, text, timestamptz) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_delete_platform_setting(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_list_platform_settings(bigint) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_put_platform_setting(text, text, text, timestamptz) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_delete_platform_setting(text) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_list_platform_settings(bigint) OWNER TO concord_platform;
ALTER FUNCTION concord_put_platform_setting(text, text, text, timestamptz) OWNER TO concord_platform;
ALTER FUNCTION concord_delete_platform_setting(text) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- audit_logs.actor_type gains 'staff'.
-- The replacement below is a superset of the dropped check, so no guarantee is lost.
-- squawk-ignore prefer-robust-stmts, ban-drop-constraint
ALTER TABLE audit_logs DROP CONSTRAINT IF EXISTS audit_logs_actor_type_check;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE audit_logs ADD CONSTRAINT audit_logs_actor_type_check
    CHECK (actor_type IN ('credential', 'mcp_token', 'user', 'system', 'staff')) NOT VALID;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- The replacement below is a superset of the dropped check, so no guarantee is lost.
-- squawk-ignore prefer-robust-stmts, ban-drop-constraint
ALTER TABLE audit_logs DROP CONSTRAINT IF EXISTS audit_logs_actor_type_check;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE audit_logs ADD CONSTRAINT audit_logs_actor_type_check
    CHECK (actor_type IN ('credential', 'mcp_token', 'user', 'system')) NOT VALID;
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_delete_platform_setting(text);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_put_platform_setting(text, text, text, timestamptz);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_list_platform_settings(bigint);
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS platform_settings;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS setting_overrides;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS organization_settings;
