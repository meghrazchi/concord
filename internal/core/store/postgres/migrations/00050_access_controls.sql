-- Organization access controls (PLAN.md Phase 6): the organization a single
-- sign-on session is bound to, and room for an IP allowlist in a setting
-- value.
--
-- user_sessions.sso_org_id is set only for a session an organization's
-- identity provider started; such a session reaches that organization
-- alone. It has no foreign key: a session of a deleted organization reaches
-- nothing (its membership is gone) and expires on its own.
--
-- The settings value checks are replaced by wider ones added NOT VALID:
-- every existing row passes them (256 is below 2048), so there is nothing
-- to validate.
--
-- Expand only: a nullable column and two widened checks.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

ALTER TABLE user_sessions ADD COLUMN IF NOT EXISTS sso_org_id uuid;

-- The replacement is a superset of the dropped check, so no guarantee is lost.
-- squawk-ignore prefer-robust-stmts, ban-drop-constraint
ALTER TABLE organization_settings DROP CONSTRAINT IF EXISTS organization_settings_value_check;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE organization_settings ADD CONSTRAINT organization_settings_value_check
    CHECK (pg_catalog.octet_length(value) BETWEEN 1 AND 2048) NOT VALID;
-- squawk-ignore prefer-robust-stmts, ban-drop-constraint
ALTER TABLE setting_overrides DROP CONSTRAINT IF EXISTS setting_overrides_value_check;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE setting_overrides ADD CONSTRAINT setting_overrides_value_check
    CHECK (pg_catalog.octet_length(value) BETWEEN 1 AND 2048) NOT VALID;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- The narrower checks come back NOT VALID, so longer rows written meanwhile
-- do not block the rollback.
-- squawk-ignore prefer-robust-stmts, ban-drop-constraint
ALTER TABLE organization_settings DROP CONSTRAINT IF EXISTS organization_settings_value_check;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE organization_settings ADD CONSTRAINT organization_settings_value_check
    CHECK (pg_catalog.octet_length(value) BETWEEN 1 AND 256) NOT VALID;
-- squawk-ignore prefer-robust-stmts, ban-drop-constraint
ALTER TABLE setting_overrides DROP CONSTRAINT IF EXISTS setting_overrides_value_check;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE setting_overrides ADD CONSTRAINT setting_overrides_value_check
    CHECK (pg_catalog.octet_length(value) BETWEEN 1 AND 256) NOT VALID;
-- squawk-ignore ban-drop-column
ALTER TABLE user_sessions DROP COLUMN IF EXISTS sso_org_id;
