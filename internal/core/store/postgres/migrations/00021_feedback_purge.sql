-- Retention of deliverability feedback reports (docs/COMPLIANCE.md §3:
-- 13 months): the cross-tenant function the Mail Core's feedback purge
-- loop calls.
--
-- Expand only: narrow concord_platform policies and grants on
-- feedback_reports (00020) and one SECURITY DEFINER function owned by
-- concord_platform, like concord_list_purgeable_bodies of 00010. The
-- function can only delete reports whose day is before p_before, oldest
-- first, at most p_limit of them; their rows go with them (ON DELETE
-- CASCADE, which runs as the tables' owner). Inside a tenant transaction it
-- deletes only that tenant's reports. It scans feedback_reports_day_idx
-- (00020). Concurrent purges may pick the same reports; the second waits
-- for the first and then deletes nothing more (a purge is idempotent), so
-- no row lock (and so no UPDATE privilege) is needed.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE POLICY platform_purge ON feedback_reports FOR SELECT TO concord_platform USING (true);
CREATE POLICY platform_purge_delete ON feedback_reports FOR DELETE TO concord_platform USING (true);
GRANT SELECT (org_id, id, day), DELETE ON feedback_reports TO concord_platform;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_purge_feedback_reports(p_before date, p_limit bigint)
RETURNS bigint
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH due AS (
        SELECT r.org_id, r.id
        FROM public.feedback_reports AS r
        WHERE r.day < p_before
          AND (public.current_app_org_id() IS NULL OR r.org_id = public.current_app_org_id())
        ORDER BY r.day, r.id
        LIMIT LEAST(GREATEST(p_limit, 0), 10000)
    ), gone AS (
        DELETE FROM public.feedback_reports AS r
        USING due
        WHERE r.org_id = due.org_id AND r.id = due.id
        RETURNING 1
    )
    SELECT count(*) FROM gone
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_purge_feedback_reports(date, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_purge_feedback_reports(date, bigint) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_purge_feedback_reports(date, bigint) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_purge_feedback_reports(date, bigint);
REVOKE SELECT (org_id, id, day), DELETE ON feedback_reports FROM concord_platform;
DROP POLICY IF EXISTS platform_purge_delete ON feedback_reports;
DROP POLICY IF EXISTS platform_purge ON feedback_reports;
