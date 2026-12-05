-- DNS drift reconciler (ADR-016 addendum, docs/DNS.md §2): the schedule of
-- every domain's next DNS check and the cross-tenant claim the reconciler
-- runs in the Mail Core.
--
-- Expand only: three new columns (nullable, or with a constant default, so
-- no table rewrite), two narrow policies and one SECURITY DEFINER function
-- owned by concord_platform, exactly like the outbox claim of 00001.
-- concord_app keeps its tenant_isolation policy unchanged; it reaches other
-- tenants' domains only through concord_claim_domain_checks, which can do
-- nothing but move next_check_at forward. The claim index is created
-- concurrently in 00004.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

ALTER TABLE domains ADD COLUMN IF NOT EXISTS next_check_at timestamptz;
ALTER TABLE domains ADD COLUMN IF NOT EXISTS last_checked_at timestamptz;
ALTER TABLE domains ADD COLUMN IF NOT EXISTS check_failures bigint NOT NULL DEFAULT 0;

-- Cross-tenant access for the claim function only: concord_platform may read
-- domains and update their schedule column, nothing else.
CREATE POLICY platform_reconcile_read ON domains FOR SELECT TO concord_platform USING (true);
CREATE POLICY platform_reconcile_update ON domains FOR UPDATE TO concord_platform
    USING (true) WITH CHECK (true);
GRANT SELECT ON domains TO concord_platform;
GRANT UPDATE (next_check_at) ON domains TO concord_platform;

-- DNS reconciler claim across tenants (one tenant inside a tenant
-- transaction). Pending domains older than p_pending_since are no longer
-- polled; the customer can still verify them on demand.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_claim_domain_checks(
    p_now timestamptz, p_lease_until timestamptz, p_pending_since timestamptz, p_limit bigint)
RETURNS SETOF domains
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH due AS (
        SELECT d.id
        FROM public.domains AS d
        WHERE d.status IN ('pending', 'active', 'degraded_dns')
          AND (d.status <> 'pending' OR d.created_at >= p_pending_since)
          AND (d.next_check_at IS NULL OR d.next_check_at <= p_now)
          AND (public.current_app_org_id() IS NULL OR d.org_id = public.current_app_org_id())
        ORDER BY d.next_check_at NULLS FIRST, d.id
        LIMIT p_limit
        FOR UPDATE SKIP LOCKED
    )
    UPDATE public.domains AS d
    SET next_check_at = p_lease_until
    FROM due
    WHERE d.id = due.id
    RETURNING d.*
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_claim_domain_checks(timestamptz, timestamptz, timestamptz, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_claim_domain_checks(timestamptz, timestamptz, timestamptz, bigint) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_claim_domain_checks(timestamptz, timestamptz, timestamptz, bigint) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_claim_domain_checks(timestamptz, timestamptz, timestamptz, bigint);
REVOKE UPDATE (next_check_at) ON domains FROM concord_platform;
REVOKE SELECT ON domains FROM concord_platform;
DROP POLICY IF EXISTS platform_reconcile_update ON domains;
DROP POLICY IF EXISTS platform_reconcile_read ON domains;
-- squawk-ignore ban-drop-column
ALTER TABLE domains DROP COLUMN IF EXISTS check_failures;
-- squawk-ignore ban-drop-column
ALTER TABLE domains DROP COLUMN IF EXISTS last_checked_at;
-- squawk-ignore ban-drop-column
ALTER TABLE domains DROP COLUMN IF EXISTS next_check_at;
