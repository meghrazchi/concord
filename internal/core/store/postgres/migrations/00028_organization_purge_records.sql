-- Organization purge records (docs/COMPLIANCE.md §3, ADR-013): the durable
-- note that an organization was purged and that the data other services
-- keep about it (search documents, inbound attachments, mailbox exports)
-- is still to be removed.
--
-- The purge deletes every PostgreSQL row of the organization, so after it
-- no service could learn from the core that an organization is gone. This
-- table is that memory: concord_purge_organization writes one row in the
-- same transaction that deletes the organization (so a purge without a
-- record, and a record without a purge, cannot happen), concord-inbox lists
-- the rows whose external data is not yet removed, removes it, and marks
-- the row done. A crash at any point leaves the row pending and the next
-- pass repeats the idempotent removal.
--
-- Expand only: one new table, two new SECURITY DEFINER functions and a new
-- body for the existing purge function (same signature, so a replica still
-- running the previous release keeps working; it merely writes no record).
-- The table has no organization foreign key (the organization is gone) and
-- no personal data: an ID and two timestamps. Only concord_org_purger,
-- which owns the three functions and cannot log in, holds rights on it;
-- concord_app and concord_platform hold none.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- The migrator must be able to replace functions owned by the role.
-- +goose StatementBegin
DO $roles$
BEGIN
    IF NOT pg_catalog.pg_has_role(current_user, 'concord_org_purger', 'SET') THEN
        EXECUTE pg_catalog.format('GRANT concord_org_purger TO %I', current_user);
    END IF;
END
$roles$;
-- +goose StatementEnd

CREATE TABLE IF NOT EXISTS purged_organizations (
    organization_id          uuid PRIMARY KEY,
    purged_at                timestamptz NOT NULL,
    external_cleanup_done_at timestamptz
);

-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS purged_organizations_pending_idx
    ON purged_organizations (purged_at, organization_id)
    WHERE external_cleanup_done_at IS NULL;

REVOKE ALL ON purged_organizations FROM PUBLIC, concord_app, concord_platform;
GRANT SELECT, INSERT, UPDATE, DELETE ON purged_organizations TO concord_org_purger;

-- The purge, now recording itself. The record is written after the
-- organization row was deleted, in the same transaction.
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
    INSERT INTO public.purged_organizations (organization_id, purged_at)
    VALUES (p_org, pg_catalog.now())
    ON CONFLICT (organization_id) DO NOTHING;
    RETURN true;
END
$fn$;
-- +goose StatementEnd

-- Purged organizations whose external data is not yet removed, oldest
-- first, at most p_limit (and 100). Inside a tenant transaction it only
-- sees that tenant. It changes nothing.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_list_purged_organizations(p_limit bigint)
RETURNS TABLE (organization_id uuid)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT p.organization_id
    FROM public.purged_organizations AS p
    WHERE p.external_cleanup_done_at IS NULL
      AND (public.current_app_org_id() IS NULL OR p.organization_id = public.current_app_org_id())
    ORDER BY p.purged_at, p.organization_id
    LIMIT LEAST(GREATEST(p_limit, 0), 100)
$fn$;
-- +goose StatementEnd

-- Marks the organization's external data removed and reports whether the
-- record was pending (a repeat is false, not an error). Records finished
-- more than 30 days ago are deleted, at most 100 per call, so the table
-- stays small without a job of its own.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_complete_organization_cleanup(p_org uuid)
RETURNS boolean
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
DECLARE
    v_marked bigint;
BEGIN
    IF public.current_app_org_id() IS NOT NULL AND public.current_app_org_id() <> p_org THEN
        RETURN false;
    END IF;
    UPDATE public.purged_organizations AS p
    SET external_cleanup_done_at = pg_catalog.now()
    WHERE p.organization_id = p_org AND p.external_cleanup_done_at IS NULL;
    GET DIAGNOSTICS v_marked = ROW_COUNT;
    DELETE FROM public.purged_organizations AS old
    WHERE old.organization_id IN (
        SELECT f.organization_id FROM public.purged_organizations AS f
        WHERE f.external_cleanup_done_at < pg_catalog.now() - interval '30 days'
        ORDER BY f.external_cleanup_done_at
        LIMIT 100
    );
    RETURN v_marked > 0;
END
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_list_purged_organizations(bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_complete_organization_cleanup(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_list_purged_organizations(bigint) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_complete_organization_cleanup(uuid) TO concord_app;

GRANT CREATE ON SCHEMA public TO concord_org_purger;
ALTER FUNCTION concord_list_purged_organizations(bigint) OWNER TO concord_org_purger;
ALTER FUNCTION concord_complete_organization_cleanup(uuid) OWNER TO concord_org_purger;
REVOKE CREATE ON SCHEMA public FROM concord_org_purger;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- The purge function returns to its 00027 body (no record).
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

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_complete_organization_cleanup(uuid);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_list_purged_organizations(bigint);
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS purged_organizations;
