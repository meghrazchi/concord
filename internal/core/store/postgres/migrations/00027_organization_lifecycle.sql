-- Organization lifecycle (docs/COMPLIANCE.md §3, ADR-026): suspension by
-- platform staff and deletion by the owner with a 30-day grace period, and
-- the cross-tenant functions the purge job in the Mail Core calls once the
-- grace period has passed.
--
-- Expand only: four nullable columns on organizations (no default, so no
-- table rewrite; organizations has one row per tenant), narrow
-- concord_platform policies and grants, and two SECURITY DEFINER functions
-- owned by concord_platform, like concord_purge_feedback_reports of 00021.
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

-- The purge job reads which organizations are due across tenants, and
-- deletes them (and their database-stored bodies) through the function.
-- organizations already has platform_purge_read (00010).
GRANT SELECT (deleted_at) ON organizations TO concord_platform;
CREATE POLICY platform_purge_delete ON organizations FOR DELETE TO concord_platform USING (true);
GRANT DELETE ON organizations TO concord_platform;

CREATE POLICY platform_purge_read ON message_blobs FOR SELECT TO concord_platform USING (true);
CREATE POLICY platform_purge_delete ON message_blobs FOR DELETE TO concord_platform USING (true);
GRANT SELECT (org_id), DELETE ON message_blobs TO concord_platform;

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

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_list_purgeable_organizations(timestamptz, bigint) OWNER TO concord_platform;
ALTER FUNCTION concord_purge_organization(uuid, timestamptz) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_purge_organization(uuid, timestamptz);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_list_purgeable_organizations(timestamptz, bigint);
DROP POLICY IF EXISTS platform_purge_delete ON message_blobs;
DROP POLICY IF EXISTS platform_purge_read ON message_blobs;
REVOKE SELECT (org_id), DELETE ON message_blobs FROM concord_platform;
DROP POLICY IF EXISTS platform_purge_delete ON organizations;
REVOKE DELETE ON organizations FROM concord_platform;
REVOKE SELECT (deleted_at) ON organizations FROM concord_platform;
-- squawk-ignore ban-drop-column
ALTER TABLE organizations DROP COLUMN IF EXISTS deleted_at;
-- squawk-ignore ban-drop-column
ALTER TABLE organizations DROP COLUMN IF EXISTS trust_tier_before_suspension;
-- squawk-ignore ban-drop-column
ALTER TABLE organizations DROP COLUMN IF EXISTS suspension_code;
-- squawk-ignore ban-drop-column
ALTER TABLE organizations DROP COLUMN IF EXISTS suspended_at;
