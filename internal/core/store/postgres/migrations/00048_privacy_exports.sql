-- Data exports and the staff audit view (docs/COMPLIANCE.md section 2,
-- ports.PrivacyStore and ports.AuditStore). Expand only: one new tenant table
-- with its indexes, row-level security and grants, and two SECURITY DEFINER
-- functions. Nothing existing changes.
--
-- privacy_exports are the asynchronous export jobs. The archive itself lives
-- in the blob store under blob_key until expires_at; the row keeps no content.
-- At most one export of a subject is pending at a time. lease_until is the
-- claim lease of the runner; a new job is due at its creation time, and a
-- completed one is claimed again once it has expired, to delete the archive.
--
-- concord_claim_privacy_exports and concord_list_platform_audit are owned by
-- concord_platform, which reads across tenants through explicit policies (the
-- audit_logs one exists since 00047). Both narrow themselves to the current
-- tenant when one is set.
--
-- The table is new and empty, so its indexes are created with it.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS privacy_exports (
    id              uuid PRIMARY KEY,
    org_id          uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    subject         text NOT NULL CHECK (subject IN ('organization', 'user')),
    subject_user_id uuid,
    requested_by    text NOT NULL,
    status          text NOT NULL CHECK (status IN ('pending', 'completed', 'failed', 'expired')),
    blob_key        text,
    size_bytes      bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    attempts        bigint NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    lease_until     timestamptz NOT NULL,
    failure_code    text,
    created_at      timestamptz NOT NULL,
    completed_at    timestamptz,
    expires_at      timestamptz,
    CHECK ((subject = 'user') = (subject_user_id IS NOT NULL))
);
-- squawk-ignore require-concurrent-index-creation
CREATE UNIQUE INDEX IF NOT EXISTS privacy_exports_pending_key
    ON privacy_exports (org_id, subject, COALESCE(subject_user_id, '00000000-0000-0000-0000-000000000000'::uuid))
    WHERE status = 'pending';
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS privacy_exports_org_created_idx
    ON privacy_exports (org_id, created_at DESC, id DESC);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS privacy_exports_due_idx
    ON privacy_exports (lease_until, id) WHERE status IN ('pending', 'completed');

-- squawk-ignore prefer-robust-stmts
ALTER TABLE privacy_exports ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE privacy_exports FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON privacy_exports
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY platform_claim_read ON privacy_exports FOR SELECT TO concord_platform USING (true);
CREATE POLICY platform_claim_update ON privacy_exports FOR UPDATE TO concord_platform
    USING (true) WITH CHECK (true);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_claim_privacy_exports(p_now timestamptz, p_lease_until timestamptz, p_limit bigint)
RETURNS SETOF privacy_exports
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH due AS (
        SELECT e.id
        FROM public.privacy_exports AS e
        WHERE (e.status = 'pending' OR (e.status = 'completed' AND e.expires_at <= p_now))
          AND e.lease_until <= p_now
          AND (public.current_app_org_id() IS NULL OR e.org_id = public.current_app_org_id())
        ORDER BY e.lease_until, e.id
        LIMIT p_limit
        FOR UPDATE SKIP LOCKED
    )
    UPDATE public.privacy_exports AS e
    SET attempts = e.attempts + 1, lease_until = p_lease_until
    FROM due
    WHERE e.id = due.id
    RETURNING e.*
$fn$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_list_platform_audit(
    p_org uuid, p_actor_type text, p_actor_id text, p_action text,
    p_from timestamptz, p_to timestamptz,
    p_before_at timestamptz, p_before_id uuid, p_limit bigint)
RETURNS SETOF audit_logs
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT a.*
    FROM public.audit_logs AS a
    WHERE (p_org IS NULL OR a.org_id = p_org)
      AND (public.current_app_org_id() IS NULL OR a.org_id = public.current_app_org_id())
      AND (p_actor_type = '' OR a.actor_type = p_actor_type)
      AND (p_actor_id = '' OR a.actor_id = p_actor_id)
      AND (p_action = '' OR a.action = p_action
           OR (pg_catalog.right(p_action, 1) = '.' AND pg_catalog.starts_with(a.action, p_action)))
      AND a.occurred_at >= p_from AND a.occurred_at < p_to
      AND (a.occurred_at, a.id) < (p_before_at, p_before_id)
    ORDER BY a.occurred_at DESC, a.id DESC
    LIMIT p_limit
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_claim_privacy_exports(timestamptz, timestamptz, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_claim_privacy_exports(timestamptz, timestamptz, bigint) TO concord_app;
REVOKE ALL ON FUNCTION concord_list_platform_audit(uuid, text, text, text, timestamptz, timestamptz, timestamptz, uuid, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_list_platform_audit(uuid, text, text, text, timestamptz, timestamptz, timestamptz, uuid, bigint) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_claim_privacy_exports(timestamptz, timestamptz, bigint) OWNER TO concord_platform;
ALTER FUNCTION concord_list_platform_audit(uuid, text, text, text, timestamptz, timestamptz, timestamptz, uuid, bigint) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

REVOKE ALL ON privacy_exports FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE ON privacy_exports TO concord_app;
GRANT SELECT, UPDATE ON privacy_exports TO concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_list_platform_audit(uuid, text, text, text, timestamptz, timestamptz, timestamptz, uuid, bigint);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_claim_privacy_exports(timestamptz, timestamptz, bigint);
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS privacy_exports;
