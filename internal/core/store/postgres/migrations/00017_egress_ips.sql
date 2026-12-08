-- Egress IP inventory and warmup history (PLAN.md §3 block 16,
-- docs/DELIVERABILITY.md §4.1–§4.2, ADR-008).
--
-- Platform tables: they have no org_id and hold no tenant data. Neither
-- concord_app nor PUBLIC holds any privilege on them; concord_platform
-- owns the three SECURITY DEFINER functions the Mail Core calls (list,
-- upsert, decide a day), so the runtime role can only make the changes
-- those functions allow: it can neither delete an IP nor rewrite the
-- warmup history.
--
-- Expand only: two new tables and three functions, nothing existing
-- changes. The tables are small (one row per egress IP, one per IP and
-- day), so their indexes are created with them.
--
-- Deviations from PLAN.md, documented in docs/DELIVERABILITY.md §4.2:
-- egress_ips gains warmup_stage, stage_day and updated_at, and its status
-- set adds 'paused'; ip_warmup_daily keeps one row per IP and day (the
-- caps are the same for every ISP family, and the outcomes are counted
-- per pool until KumoMTA's egress source is relayed with each result).

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS egress_ips (
    id                uuid PRIMARY KEY,
    ip                inet NOT NULL,
    pool              text NOT NULL CHECK (pool ~ '^(probation|tx|mkt|ded_org_[0-9A-Z]{26})$'),
    -- PTR = EHLO = KumoMTA source name.
    hostname          text NOT NULL CHECK (char_length(hostname) BETWEEN 3 AND 253),
    status            text NOT NULL DEFAULT 'warming'
                      CHECK (status IN ('warming', 'active', 'paused', 'draining', 'quarantined', 'retired')),
    warmup_started_at timestamptz,
    warmup_stage      bigint NOT NULL DEFAULT 0 CHECK (warmup_stage >= 0),
    stage_day         date,
    listed_on         text[] NOT NULL DEFAULT '{}',
    created_at        timestamptz NOT NULL,
    updated_at        timestamptz NOT NULL,
    CONSTRAINT egress_ips_ip_key UNIQUE (ip),
    CONSTRAINT egress_ips_hostname_key UNIQUE (hostname)
);

CREATE TABLE IF NOT EXISTS ip_warmup_daily (
    ip_id             uuid NOT NULL REFERENCES egress_ips (id) ON DELETE CASCADE,
    day               date NOT NULL,
    from_stage        bigint NOT NULL CHECK (from_stage >= 0),
    to_stage          bigint NOT NULL CHECK (to_stage >= 0),
    verdict           text NOT NULL CHECK (verdict IN ('advance', 'hold', 'back_off')),
    daily_cap         bigint NOT NULL CHECK (daily_cap >= 0),
    delivered         bigint NOT NULL DEFAULT 0 CHECK (delivered >= 0),
    bounced           bigint NOT NULL DEFAULT 0 CHECK (bounced >= 0),
    hard_bounced      bigint NOT NULL DEFAULT 0 CHECK (hard_bounced >= 0),
    complained        bigint NOT NULL DEFAULT 0 CHECK (complained >= 0),
    deferred          bigint NOT NULL DEFAULT 0 CHECK (deferred >= 0),
    decided_at        timestamptz NOT NULL,
    -- Leads with ip_id: also the covering index of the foreign key.
    PRIMARY KEY (ip_id, day)
);

REVOKE ALL ON egress_ips, ip_warmup_daily FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE ON egress_ips TO concord_platform;
GRANT SELECT, INSERT ON ip_warmup_daily TO concord_platform;

-- The inventory, ordered by pool, then address, at most p_limit rows.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_list_egress_ips(p_limit bigint)
RETURNS TABLE (id uuid, ip inet, pool text, hostname text, status text, warmup_started_at timestamptz,
               warmup_stage bigint, stage_day date, updated_at timestamptz)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT e.id, e.ip, e.pool, e.hostname, e.status, e.warmup_started_at, e.warmup_stage, e.stage_day, e.updated_at
    FROM public.egress_ips AS e
    ORDER BY e.pool, e.ip
    LIMIT p_limit
$fn$;
-- +goose StatementEnd

-- Inserts an IP, or updates the one with the same address (its id stays).
-- A hostname held by another IP is a unique violation.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_put_egress_ip(
    p_id uuid, p_ip inet, p_pool text, p_hostname text, p_status text, p_warmup_started_at timestamptz,
    p_warmup_stage bigint, p_stage_day date, p_updated_at timestamptz)
RETURNS void
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    INSERT INTO public.egress_ips AS e (
        id, ip, pool, hostname, status, warmup_started_at, warmup_stage, stage_day, created_at, updated_at)
    VALUES (p_id, p_ip, p_pool, p_hostname, p_status, p_warmup_started_at, p_warmup_stage, p_stage_day,
            p_updated_at, p_updated_at)
    ON CONFLICT (ip) DO UPDATE SET
        pool = EXCLUDED.pool,
        hostname = EXCLUDED.hostname,
        status = EXCLUDED.status,
        warmup_started_at = EXCLUDED.warmup_started_at,
        warmup_stage = EXCLUDED.warmup_stage,
        stage_day = EXCLUDED.stage_day,
        updated_at = EXCLUDED.updated_at
$fn$;
-- +goose StatementEnd

-- Records the warmup decision of p_day for one IP, only while its stage
-- is still p_from_stage and its stage day is before p_day, so concurrent
-- deciders decide each day once. Returns whether it applied.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_decide_egress_warmup(
    p_id uuid, p_day date, p_from_stage bigint, p_to_stage bigint, p_status text, p_verdict text,
    p_daily_cap bigint, p_delivered bigint, p_bounced bigint, p_hard_bounced bigint, p_complained bigint,
    p_deferred bigint, p_now timestamptz)
RETURNS boolean
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH moved AS (
        UPDATE public.egress_ips AS e
        SET warmup_stage = p_to_stage, status = p_status, stage_day = p_day, updated_at = p_now
        WHERE e.id = p_id AND e.warmup_stage = p_from_stage
          AND (e.stage_day IS NULL OR e.stage_day < p_day)
        RETURNING e.id
    ), recorded AS (
        INSERT INTO public.ip_warmup_daily (
            ip_id, day, from_stage, to_stage, verdict, daily_cap, delivered, bounced, hard_bounced,
            complained, deferred, decided_at)
        SELECT moved.id, p_day, p_from_stage, p_to_stage, p_verdict, p_daily_cap, p_delivered, p_bounced,
               p_hard_bounced, p_complained, p_deferred, p_now
        FROM moved
        ON CONFLICT (ip_id, day) DO NOTHING
        RETURNING 1
    )
    SELECT EXISTS (SELECT 1 FROM moved)
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_list_egress_ips(bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_put_egress_ip(uuid, inet, text, text, text, timestamptz, bigint, date, timestamptz) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_decide_egress_warmup(
    uuid, date, bigint, bigint, text, text, bigint, bigint, bigint, bigint, bigint, bigint, timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_list_egress_ips(bigint) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_put_egress_ip(uuid, inet, text, text, text, timestamptz, bigint, date, timestamptz) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_decide_egress_warmup(
    uuid, date, bigint, bigint, text, text, bigint, bigint, bigint, bigint, bigint, bigint, timestamptz) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_list_egress_ips(bigint) OWNER TO concord_platform;
ALTER FUNCTION concord_put_egress_ip(uuid, inet, text, text, text, timestamptz, bigint, date, timestamptz) OWNER TO concord_platform;
ALTER FUNCTION concord_decide_egress_warmup(
    uuid, date, bigint, bigint, text, text, bigint, bigint, bigint, bigint, bigint, bigint, timestamptz) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_decide_egress_warmup(
    uuid, date, bigint, bigint, text, text, bigint, bigint, bigint, bigint, bigint, bigint, timestamptz);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_put_egress_ip(uuid, inet, text, text, text, timestamptz, bigint, date, timestamptz);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_list_egress_ips(bigint);
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS ip_warmup_daily;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS egress_ips;
