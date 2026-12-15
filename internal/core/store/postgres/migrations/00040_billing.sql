-- Plans and the billing export ledger (PLAN.md Phase 6, ADR-027 and its
-- 2026-12-15 addendum).
--
-- organizations.plan names a plan of the catalog that ships with the core
-- (internal/core/plan/plans.yaml). The empty default is an organization
-- that predates plans: it keeps daily_send_quota until staff assign a plan.
-- Adding a column with a constant default does not rewrite the table.
--
-- billing_exports is the ledger of what was reported to the billing
-- provider: one row per organization, UTC day, metric and revision. The
-- primary key makes a report exactly-once in effect: a second row for the
-- same revision conflicts, so a restart or a second replica never records
-- (and the provider, which dedupes on idempotency_key, never bills) twice.
-- A later correction of a day is a new revision holding the difference.
--
-- billing_customers holds the opaque provider reference of an organization,
-- never card data (ADR-027 point 5).
--
-- concord_list_billing_balances is the cross-tenant read of the exporter:
-- per organization and day, the usage_daily total next to what the ledger
-- holds, like concord_meter_usage (00007) a SECURITY DEFINER function owned
-- by concord_platform. Tenants reach their own rows through RLS only; they
-- cannot write the ledger's counterpart (usage_daily).
--
-- Expand only: one column with a constant default, two new tables, one
-- function.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

ALTER TABLE organizations ADD COLUMN IF NOT EXISTS plan text NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS billing_exports (
    org_id          uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    usage_day       date NOT NULL,
    metric          text NOT NULL CHECK (metric IN ('recipients_accepted')),
    revision        integer NOT NULL CHECK (revision >= 1),
    quantity        bigint NOT NULL CHECK (quantity > 0),
    idempotency_key text NOT NULL,
    provider        text NOT NULL,
    exported_at     timestamptz NOT NULL,
    PRIMARY KEY (org_id, usage_day, metric, revision),
    UNIQUE (idempotency_key)
);

CREATE TABLE IF NOT EXISTS billing_customers (
    org_id       uuid PRIMARY KEY REFERENCES organizations (id) ON DELETE CASCADE,
    customer_ref text NOT NULL CHECK (customer_ref <> ''),
    provider     text NOT NULL,
    synced_at    timestamptz NOT NULL
);

-- squawk-ignore prefer-robust-stmts
ALTER TABLE billing_exports ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE billing_exports FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing_exports
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
-- squawk-ignore prefer-robust-stmts
ALTER TABLE billing_customers ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE billing_customers FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing_customers
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

REVOKE ALL ON billing_exports FROM PUBLIC;
REVOKE ALL ON billing_customers FROM PUBLIC;
GRANT SELECT, INSERT ON billing_exports TO concord_app;
GRANT SELECT, INSERT, UPDATE ON billing_customers TO concord_app;

-- The function reads the ledger across tenants as concord_platform.
CREATE POLICY platform_billing_read ON billing_exports FOR SELECT TO concord_platform USING (true);
GRANT SELECT ON billing_exports TO concord_platform;

-- Per organization and day: what usage_daily holds (recipients accepted,
-- all streams) and what the ledger holds. p_only_open keeps the days where
-- they differ. Keyset pagination by (org_id, day): rows after the cursor. The
-- result is a JSON array of {org_id, day, usage, exported, revisions}.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_list_billing_balances(
    p_from date, p_to date, p_only_open boolean,
    p_after_org uuid, p_after_day date, p_limit bigint)
RETURNS jsonb
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH used AS (
        SELECT u.org_id, u.day, sum(u.accepted)::bigint AS usage
        FROM public.usage_daily AS u
        WHERE u.day BETWEEN p_from AND p_to
          AND (public.current_app_org_id() IS NULL OR u.org_id = public.current_app_org_id())
        GROUP BY u.org_id, u.day
    ), ledger AS (
        SELECT b.org_id, b.usage_day, sum(b.quantity)::bigint AS exported, count(*)::integer AS revisions
        FROM public.billing_exports AS b
        WHERE b.metric = 'recipients_accepted' AND b.usage_day BETWEEN p_from AND p_to
        GROUP BY b.org_id, b.usage_day
    )
    SELECT COALESCE(jsonb_agg(page ORDER BY page.org_id, page.day), '[]'::jsonb)
    FROM (
        SELECT used.org_id, used.day, used.usage,
               COALESCE(ledger.exported, 0) AS exported, COALESCE(ledger.revisions, 0) AS revisions
        FROM used
        LEFT JOIN ledger ON ledger.org_id = used.org_id AND ledger.usage_day = used.day
        WHERE (NOT p_only_open OR used.usage <> COALESCE(ledger.exported, 0))
          AND (used.org_id, used.day) > (p_after_org, p_after_day)
        ORDER BY used.org_id, used.day
        LIMIT p_limit
    ) AS page
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_list_billing_balances(date, date, boolean, uuid, date, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_list_billing_balances(date, date, boolean, uuid, date, bigint) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_list_billing_balances(date, date, boolean, uuid, date, bigint) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_list_billing_balances(date, date, boolean, uuid, date, bigint);
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS billing_customers;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS billing_exports;
-- squawk-ignore ban-drop-column
ALTER TABLE organizations DROP COLUMN IF EXISTS plan;
