-- Schedules (PLAN.md Phase 6, schema block 8; ARCHITECTURE.md section 4.5;
-- ports.ScheduleStore): one-off, cron and recipient-time-zone sends, claimed
-- by concord-scheduler under a fencing token.
--
-- schedules.lease_epoch is the fencing token. The claim bumps it, and every
-- later state change of a run (renew, slot done, complete) names the epoch it
-- was claimed under and writes only while that epoch is still the row's, so a
-- scheduler that stalled past its lease commits nothing. status 'running'
-- with a lease_until in the past is a claim whose scheduler died; the next
-- claim takes it over with a higher epoch.
--
-- schedule_slots is the progress of a recipient_tz schedule: one row per
-- time zone of its recipients with the instant that zone reaches the local
-- time. A zone is sent once: its row is completed under the epoch that sent
-- it.
--
-- Expand only: two new tenant tables with their indexes, row-level security
-- and grants, and one SECURITY DEFINER function owned by concord_platform for
-- the cross-tenant claim, exactly like concord_claim_domain_checks (00003).
-- concord_app keeps its tenant_isolation policy; it reaches other tenants'
-- schedules only through the function, which can do nothing but take a lease.
-- The tables are new and empty, so their indexes are created with them.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS schedules (
    id              uuid PRIMARY KEY,
    org_id          uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    domain_id       uuid NOT NULL,
    kind            text NOT NULL CHECK (kind IN ('one_off', 'recipient_tz', 'cron')),
    cron_expr       text,
    timezone        text NOT NULL DEFAULT 'UTC',
    -- recipient_tz: the wall-clock date and time each recipient is sent at,
    -- in the recipient's own zone (no zone, by design).
    -- squawk-ignore prefer-timestamp-tz
    local_run_at    timestamp,
    next_run_at     timestamptz NOT NULL,
    lease_epoch     bigint NOT NULL DEFAULT 0,
    lease_until     timestamptz,
    -- A counter capped at 5.
    -- squawk-ignore prefer-bigint-over-int
    run_attempts    integer NOT NULL DEFAULT 0,
    completed_epoch bigint NOT NULL DEFAULT 0,
    status          text NOT NULL DEFAULT 'active'
                    CHECK (status IN ('active', 'running', 'paused', 'completed', 'canceled')),
    payload_json    jsonb NOT NULL,
    run_count       bigint NOT NULL DEFAULT 0,
    last_run_at     timestamptz,
    last_run_outcome text CHECK (last_run_outcome IN ('sent', 'partial', 'failed', 'abandoned')),
    last_run_reason text,
    created_at      timestamptz NOT NULL,
    updated_at      timestamptz NOT NULL,
    CONSTRAINT schedules_cron_expr_matches_kind CHECK ((kind = 'cron') = (cron_expr IS NOT NULL)),
    CONSTRAINT schedules_local_run_at_matches_kind CHECK ((kind = 'recipient_tz') = (local_run_at IS NOT NULL)),
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS schedules_org_created_idx ON schedules (org_id, created_at DESC, id DESC);
-- The claim's two lookups: due active rows, and running rows whose lease ended.
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS schedules_due_idx ON schedules (next_run_at, id) WHERE status = 'active';
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS schedules_lease_idx ON schedules (lease_until, id) WHERE status = 'running';

CREATE TABLE IF NOT EXISTS schedule_slots (
    org_id          uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    schedule_id     uuid NOT NULL REFERENCES schedules (id) ON DELETE CASCADE,
    timezone        text NOT NULL,
    due_at          timestamptz NOT NULL,
    completed_at    timestamptz,
    completed_epoch bigint,
    PRIMARY KEY (org_id, schedule_id, timezone),
    CONSTRAINT schedule_slots_completed_together CHECK ((completed_at IS NULL) = (completed_epoch IS NULL))
);

-- Row-level security exactly like 00001 (the tables are created in this
-- transaction, so this blocks nothing). goose runs the whole Up section in
-- one transaction, which squawk cannot see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE schedules ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE schedules FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON schedules
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
-- squawk-ignore prefer-robust-stmts
ALTER TABLE schedule_slots ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE schedule_slots FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON schedule_slots
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- Privileges: only what the store needs.
REVOKE ALL ON schedules FROM PUBLIC;
REVOKE ALL ON schedule_slots FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON schedules TO concord_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON schedule_slots TO concord_app;

-- Cross-tenant access for the claim function only: concord_platform may read
-- schedules and update the lease columns, nothing else.
CREATE POLICY platform_claim_read ON schedules FOR SELECT TO concord_platform USING (true);
CREATE POLICY platform_claim_update ON schedules FOR UPDATE TO concord_platform
    USING (true) WITH CHECK (true);
GRANT SELECT ON schedules TO concord_platform;
GRANT UPDATE (status, lease_epoch, lease_until, run_attempts, updated_at) ON schedules TO concord_platform;

-- The scheduler's claim: leases up to p_limit due schedules across every
-- tenant (one tenant inside a tenant transaction) and bumps lease_epoch of
-- each, which fences every earlier claim of it. A row is due when it is
-- active and next_run_at has come, or running with an expired lease (its
-- scheduler died). Rows another claim holds locked are skipped.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_claim_due_schedules(
    p_now timestamptz, p_lease_until timestamptz, p_limit bigint)
RETURNS SETOF schedules
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH due AS (
        SELECT s.id
        FROM public.schedules AS s
        WHERE ((s.status = 'active' AND s.next_run_at <= p_now)
               OR (s.status = 'running' AND s.lease_until <= p_now))
          AND (public.current_app_org_id() IS NULL OR s.org_id = public.current_app_org_id())
        ORDER BY s.next_run_at, s.id
        LIMIT p_limit
        FOR UPDATE SKIP LOCKED
    )
    UPDATE public.schedules AS s
    SET status = 'running',
        lease_epoch = s.lease_epoch + 1,
        lease_until = p_lease_until,
        run_attempts = s.run_attempts + 1,
        updated_at = p_now
    FROM due
    WHERE s.id = due.id
    RETURNING s.*
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_claim_due_schedules(timestamptz, timestamptz, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_claim_due_schedules(timestamptz, timestamptz, bigint) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_claim_due_schedules(timestamptz, timestamptz, bigint) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_claim_due_schedules(timestamptz, timestamptz, bigint);
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS schedule_slots;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS schedules;
