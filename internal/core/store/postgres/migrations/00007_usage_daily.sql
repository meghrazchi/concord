-- Usage metering (PLAN.md §3 block 17, ADR-027): the usage_daily record and
-- the cross-tenant metering function the usage aggregator runs in the Mail
-- Core.
--
-- Expand only: one new table with its policies and grants, one nullable
-- metered_at column on messages and on message_events (no default, so no
-- table rewrite), narrow concord_platform policies and column grants, and
-- one SECURITY DEFINER function owned by concord_platform, like the claim
-- functions of 00001-00003. The partial indexes the function scans are
-- created concurrently in 00008.
--
-- usage_daily is written only by concord_meter_usage: concord_app may read
-- its own tenant's rows and nothing else, so a tenant can never change its
-- own usage. Rows that exist before this migration have metered_at NULL and
-- are counted by the first metering passes (the record starts complete).
--
-- Sandbox traffic is not usage (API.md §7: sandbox data is isolated from
-- live data): messages submitted with a test-kind credential (concord_test_)
-- and their events are stamped metered_at like every other row but add
-- nothing to usage_daily. Credentials are revoked, never deleted, and their
-- kind never changes, so the decision is the same on every pass.
--
-- audit_logs stays append-only: this migration re-asserts that concord_app
-- and concord_platform hold no UPDATE, DELETE or TRUNCATE on it (00001
-- granted SELECT and INSERT only; the REVOKE is a no-op there and a guard
-- against a grant added by hand).

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

ALTER TABLE messages ADD COLUMN IF NOT EXISTS metered_at timestamptz;
ALTER TABLE message_events ADD COLUMN IF NOT EXISTS metered_at timestamptz;

CREATE TABLE IF NOT EXISTS usage_daily (
    org_id            uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    day               date NOT NULL,
    stream            text NOT NULL CHECK (stream IN ('transactional', 'marketing', 'inbound')),
    messages          bigint NOT NULL DEFAULT 0 CHECK (messages >= 0),
    accepted          bigint NOT NULL DEFAULT 0 CHECK (accepted >= 0),
    rejected          bigint NOT NULL DEFAULT 0 CHECK (rejected >= 0),
    suppressed        bigint NOT NULL DEFAULT 0 CHECK (suppressed >= 0),
    size_bytes        bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    sent              bigint NOT NULL DEFAULT 0 CHECK (sent >= 0),
    delivered         bigint NOT NULL DEFAULT 0 CHECK (delivered >= 0),
    deferred          bigint NOT NULL DEFAULT 0 CHECK (deferred >= 0),
    bounced           bigint NOT NULL DEFAULT 0 CHECK (bounced >= 0),
    complained        bigint NOT NULL DEFAULT 0 CHECK (complained >= 0),
    updated_at        timestamptz NOT NULL,
    -- Leads with org_id: also the covering index of the foreign key and of
    -- every tenant query.
    PRIMARY KEY (org_id, day, stream)
);

-- Row-level security exactly like 00001 (the table is created in this
-- transaction, so this blocks nothing). goose runs the whole Up section in
-- one transaction, which squawk cannot see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE usage_daily ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE usage_daily FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON usage_daily
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- Cross-tenant access for the metering function only: concord_platform may
-- read the columns it meters and set metered_at, nothing else, and write
-- usage_daily.
CREATE POLICY platform_meter_read ON messages FOR SELECT TO concord_platform USING (true);
CREATE POLICY platform_meter_update ON messages FOR UPDATE TO concord_platform
    USING (true) WITH CHECK (true);
CREATE POLICY platform_meter_read ON message_events FOR SELECT TO concord_platform USING (true);
CREATE POLICY platform_meter_update ON message_events FOR UPDATE TO concord_platform
    USING (true) WITH CHECK (true);
CREATE POLICY platform_meter_read ON usage_daily FOR SELECT TO concord_platform USING (true);
CREATE POLICY platform_meter_insert ON usage_daily FOR INSERT TO concord_platform WITH CHECK (true);
CREATE POLICY platform_meter_update ON usage_daily FOR UPDATE TO concord_platform
    USING (true) WITH CHECK (true);

GRANT SELECT (id, org_id, credential_id, stream, size_bytes, created_at, metered_at) ON messages TO concord_platform;
GRANT UPDATE (metered_at) ON messages TO concord_platform;
GRANT SELECT (id, org_id, message_id, event_type, occurred_at, metered_at) ON message_events TO concord_platform;
GRANT UPDATE (metered_at) ON message_events TO concord_platform;
GRANT SELECT, INSERT, UPDATE ON usage_daily TO concord_platform;
GRANT SELECT ON usage_daily TO concord_app;

-- Usage metering across tenants (one tenant inside a tenant transaction):
-- one statement claims up to p_limit unmetered messages and up to p_limit
-- unmetered events, oldest first, skipping rows another metering pass
-- holds (FOR NO KEY UPDATE does not block the foreign-key checks of event
-- inserts), marks them metered and adds them to usage_daily. Marking and
-- counting commit together, so every row is counted exactly once. Sandbox
-- rows (test-kind credential) are stamped but not counted. Messages
-- count on the UTC day of created_at, events on the UTC day of
-- occurred_at, both under the message's stream. It returns the numbers of
-- messages and events metered, as a two-element array.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_meter_usage(p_now timestamptz, p_limit bigint)
RETURNS bigint[]
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH msg AS (
        SELECT m.id
        FROM public.messages AS m
        WHERE m.metered_at IS NULL
          AND (public.current_app_org_id() IS NULL OR m.org_id = public.current_app_org_id())
        ORDER BY m.created_at, m.id
        LIMIT p_limit
        FOR NO KEY UPDATE SKIP LOCKED
    ), msg_marked AS (
        UPDATE public.messages AS m
        SET metered_at = p_now
        FROM msg
        WHERE m.id = msg.id
        RETURNING m.org_id, m.stream, m.created_at, m.size_bytes, m.credential_id
    ), ev AS (
        SELECT e.id
        FROM public.message_events AS e
        WHERE e.metered_at IS NULL
          AND (public.current_app_org_id() IS NULL OR e.org_id = public.current_app_org_id())
        ORDER BY e.occurred_at, e.id
        LIMIT p_limit
        FOR NO KEY UPDATE SKIP LOCKED
    ), ev_marked AS (
        UPDATE public.message_events AS e
        SET metered_at = p_now
        FROM ev
        WHERE e.id = ev.id
        RETURNING e.org_id, e.message_id, e.event_type, e.occurred_at
    ), deltas AS (
        SELECT mm.org_id, (mm.created_at AT TIME ZONE 'UTC')::date AS day, mm.stream,
               1::bigint AS messages, 0::bigint AS accepted, 0::bigint AS rejected, 0::bigint AS suppressed,
               mm.size_bytes, 0::bigint AS sent, 0::bigint AS delivered, 0::bigint AS deferred,
               0::bigint AS bounced, 0::bigint AS complained
        FROM msg_marked AS mm
        WHERE NOT EXISTS (
            SELECT 1 FROM public.credentials AS c
            WHERE c.org_id = mm.org_id AND c.id = mm.credential_id AND c.kind = 'test')
        UNION ALL
        SELECT em.org_id, (em.occurred_at AT TIME ZONE 'UTC')::date, m.stream,
               0, (em.event_type = 'queued')::int, (em.event_type = 'rejected')::int,
               (em.event_type = 'suppressed')::int, 0, (em.event_type = 'sent')::int,
               (em.event_type = 'delivered')::int, (em.event_type = 'deferred')::int,
               (em.event_type = 'bounced')::int, (em.event_type = 'complained')::int
        FROM ev_marked AS em
        JOIN public.messages AS m ON m.org_id = em.org_id AND m.id = em.message_id
        WHERE NOT EXISTS (
            SELECT 1 FROM public.credentials AS c
            WHERE c.org_id = m.org_id AND c.id = m.credential_id AND c.kind = 'test')
    ), totals AS (
        SELECT org_id, day, stream,
               sum(messages)::bigint AS messages, sum(accepted)::bigint AS accepted,
               sum(rejected)::bigint AS rejected, sum(suppressed)::bigint AS suppressed,
               sum(size_bytes)::bigint AS size_bytes, sum(sent)::bigint AS sent,
               sum(delivered)::bigint AS delivered, sum(deferred)::bigint AS deferred,
               sum(bounced)::bigint AS bounced, sum(complained)::bigint AS complained
        FROM deltas
        GROUP BY org_id, day, stream
    ), upserted AS (
        INSERT INTO public.usage_daily AS u (
            org_id, day, stream, messages, accepted, rejected, suppressed, size_bytes,
            sent, delivered, deferred, bounced, complained, updated_at)
        SELECT org_id, day, stream, messages, accepted, rejected, suppressed, size_bytes,
               sent, delivered, deferred, bounced, complained, p_now
        FROM totals
        -- Every pass locks usage_daily rows in key order, so concurrent
        -- passes that touch overlapping keys wait instead of deadlocking.
        ORDER BY org_id, day, stream
        ON CONFLICT (org_id, day, stream) DO UPDATE SET
            messages = u.messages + EXCLUDED.messages,
            accepted = u.accepted + EXCLUDED.accepted,
            rejected = u.rejected + EXCLUDED.rejected,
            suppressed = u.suppressed + EXCLUDED.suppressed,
            size_bytes = u.size_bytes + EXCLUDED.size_bytes,
            sent = u.sent + EXCLUDED.sent,
            delivered = u.delivered + EXCLUDED.delivered,
            deferred = u.deferred + EXCLUDED.deferred,
            bounced = u.bounced + EXCLUDED.bounced,
            complained = u.complained + EXCLUDED.complained,
            updated_at = EXCLUDED.updated_at
        RETURNING 1
    )
    SELECT ARRAY[(SELECT count(*) FROM msg_marked), (SELECT count(*) FROM ev_marked)]
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_meter_usage(timestamptz, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_meter_usage(timestamptz, bigint) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_meter_usage(timestamptz, bigint) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- audit_logs is append-only for every runtime role (PLAN.md §3).
REVOKE UPDATE, DELETE, TRUNCATE ON audit_logs FROM concord_app, concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_meter_usage(timestamptz, bigint);
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS usage_daily;
REVOKE UPDATE (metered_at) ON message_events FROM concord_platform;
REVOKE SELECT (id, org_id, message_id, event_type, occurred_at, metered_at) ON message_events FROM concord_platform;
REVOKE UPDATE (metered_at) ON messages FROM concord_platform;
REVOKE SELECT (id, org_id, credential_id, stream, size_bytes, created_at, metered_at) ON messages FROM concord_platform;
DROP POLICY IF EXISTS platform_meter_update ON message_events;
DROP POLICY IF EXISTS platform_meter_read ON message_events;
DROP POLICY IF EXISTS platform_meter_update ON messages;
DROP POLICY IF EXISTS platform_meter_read ON messages;
-- squawk-ignore ban-drop-column
ALTER TABLE message_events DROP COLUMN IF EXISTS metered_at;
-- squawk-ignore ban-drop-column
ALTER TABLE messages DROP COLUMN IF EXISTS metered_at;
