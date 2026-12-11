-- Organization lifecycle (docs/COMPLIANCE.md §3, ADR-026): suspension by
-- platform staff and deletion by the owner with a 30-day grace period, and
-- the cross-tenant functions the purge job in the Mail Core calls once the
-- grace period has passed.
--
-- Expand only: four nullable columns on organizations (no default, so no
-- table rewrite; organizations has one row per tenant), a dedicated
-- NOLOGIN role concord_org_purger, and two SECURITY DEFINER functions it
-- owns. The role exists so that the DELETE rights the purge needs on
-- organizations and message_blobs are held by these two functions alone:
-- giving them to concord_platform would widen every function that role
-- owns (the body purge, the usage and DKIM scans, 00021).
--
-- A suspension and a deletion both lock the organization the same way:
-- trust_tier becomes 'suspended' (which the send policy, the relay and the
-- credential check already refuse), and trust_tier_before_suspension keeps
-- the tier to return to. suspended_at (staff) and deleted_at (owner) say
-- which of the two hold it, so lifting one does not lift the other.
--
-- concord_purge_organization deletes the organization row; every tenant
-- table references it with ON DELETE CASCADE (which runs as the tables'
-- owner, past row-level security) except message_blobs, which has no
-- foreign key and is deleted by the function, audit_logs and
-- identity_events, which are kept on purpose (docs/COMPLIANCE.md §3: the
-- audit log survives organization deletion). An integration test lists
-- every table with an org_id column and fails for one the purge leaves
-- behind that is not on that list.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

ALTER TABLE organizations
    ADD COLUMN IF NOT EXISTS suspended_at timestamptz,
    ADD COLUMN IF NOT EXISTS suspension_code text
        CONSTRAINT organizations_suspension_code_check
        CHECK (suspension_code IN ('abuse', 'payment', 'legal', 'security', 'customer_request')),
    ADD COLUMN IF NOT EXISTS trust_tier_before_suspension text
        CONSTRAINT organizations_trust_tier_before_suspension_check
        CHECK (trust_tier_before_suspension IN ('probation', 'verified', 'enterprise_dedicated')),
    ADD COLUMN IF NOT EXISTS deleted_at timestamptz;

-- +goose StatementBegin
DO $roles$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'concord_org_purger') THEN
        CREATE ROLE concord_org_purger NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION;
    END IF;
    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_roles
        WHERE rolname = 'concord_org_purger' AND (rolsuper OR rolbypassrls)
    ) THEN
        RAISE EXCEPTION 'concord_org_purger must not be SUPERUSER or BYPASSRLS';
    END IF;
END
$roles$;
-- +goose StatementEnd

-- The purge functions read which organizations are due across tenants and
-- delete them (and their database-stored bodies). Deleting an organization
-- row cascades through the tenant tables as their owner, so the role needs
-- nothing on them.
GRANT USAGE ON SCHEMA public TO concord_org_purger;
CREATE POLICY org_purger_read ON organizations FOR SELECT TO concord_org_purger USING (true);
CREATE POLICY org_purger_delete ON organizations FOR DELETE TO concord_org_purger USING (true);
GRANT SELECT (id, deleted_at), DELETE ON organizations TO concord_org_purger;

CREATE POLICY org_purger_read ON message_blobs FOR SELECT TO concord_org_purger USING (true);
CREATE POLICY org_purger_delete ON message_blobs FOR DELETE TO concord_org_purger USING (true);
GRANT SELECT (org_id), DELETE ON message_blobs TO concord_org_purger;

-- Organizations whose deletion was requested at or before p_before, oldest
-- first, at most p_limit (and 100). Inside a tenant transaction it only
-- sees that tenant.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_list_purgeable_organizations(p_before timestamptz, p_limit bigint)
RETURNS TABLE (org_id uuid)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT o.id
    FROM public.organizations AS o
    WHERE o.deleted_at IS NOT NULL
      AND o.deleted_at <= p_before
      AND (public.current_app_org_id() IS NULL OR o.id = public.current_app_org_id())
    ORDER BY o.deleted_at, o.id
    LIMIT LEAST(GREATEST(p_limit, 0), 100)
$fn$;
-- +goose StatementEnd

-- Deletes the organization when its deletion was requested at or before
-- p_deleted_before and reports whether it did. The condition is part of
-- the DELETE, so a restore that commits first is honored: the statement
-- then matches nothing. The database-stored bodies go in the same
-- transaction, and only after the organization row was deleted.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_purge_organization(p_org uuid, p_deleted_before timestamptz)
RETURNS boolean
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
DECLARE
    v_deleted bigint;
BEGIN
    IF public.current_app_org_id() IS NOT NULL AND public.current_app_org_id() <> p_org THEN
        RETURN false;
    END IF;
    DELETE FROM public.organizations AS o
    WHERE o.id = p_org AND o.deleted_at IS NOT NULL AND o.deleted_at <= p_deleted_before;
    GET DIAGNOSTICS v_deleted = ROW_COUNT;
    IF v_deleted = 0 THEN
        RETURN false;
    END IF;
    DELETE FROM public.message_blobs AS b WHERE b.org_id = p_org;
    RETURN true;
END
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_list_purgeable_organizations(timestamptz, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_purge_organization(uuid, timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_list_purgeable_organizations(timestamptz, bigint) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_purge_organization(uuid, timestamptz) TO concord_app;

GRANT CREATE ON SCHEMA public TO concord_org_purger;
ALTER FUNCTION concord_list_purgeable_organizations(timestamptz, bigint) OWNER TO concord_org_purger;
ALTER FUNCTION concord_purge_organization(uuid, timestamptz) OWNER TO concord_org_purger;
REVOKE CREATE ON SCHEMA public FROM concord_org_purger;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_purge_organization(uuid, timestamptz);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_list_purgeable_organizations(timestamptz, bigint);
DROP POLICY IF EXISTS org_purger_delete ON message_blobs;
DROP POLICY IF EXISTS org_purger_read ON message_blobs;
REVOKE SELECT (org_id), DELETE ON message_blobs FROM concord_org_purger;
DROP POLICY IF EXISTS org_purger_delete ON organizations;
DROP POLICY IF EXISTS org_purger_read ON organizations;
REVOKE SELECT (id, deleted_at), DELETE ON organizations FROM concord_org_purger;
REVOKE ALL ON SCHEMA public FROM concord_org_purger;
-- The role is cluster-wide and may be used by other databases; it is left
-- in place, like concord_identity (00005).
-- squawk-ignore ban-drop-column
ALTER TABLE organizations DROP COLUMN IF EXISTS deleted_at;
-- squawk-ignore ban-drop-column
ALTER TABLE organizations DROP COLUMN IF EXISTS trust_tier_before_suspension;
-- squawk-ignore ban-drop-column
ALTER TABLE organizations DROP COLUMN IF EXISTS suspension_code;
-- squawk-ignore ban-drop-column
ALTER TABLE organizations DROP COLUMN IF EXISTS suspended_at;
