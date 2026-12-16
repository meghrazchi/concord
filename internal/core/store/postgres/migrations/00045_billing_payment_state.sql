-- Payment state, webhook replay protection and the customer lookup of the
-- Stripe billing driver (ADR-027 addendum 2026-12-16).
--
-- billing_payment_state is per organization (tenant data, forced row-level
-- security like every tenant table): a row exists only while a payment has
-- failed. status is 'grace' (the organization keeps sending) until the core
-- moves it to the restricted plan ('restricted'); previous_plan is what a
-- payment gives back. A row is removed when the customer pays again.
--
-- billing_webhook_events is the replay store: the provider's opaque event
-- IDs, no org_id and no tenant data (the event arrives before the core knows
-- which organization it is about). Like platform_settings (00042) neither
-- concord_app nor PUBLIC holds a privilege on it; concord_platform owns the
-- SECURITY DEFINER functions the Mail Core calls (ADR-003 addendum,
-- cross-tenant work). The core prunes IDs older than the provider's retry
-- window.
--
-- Cross-tenant reads, as SECURITY DEFINER functions owned by
-- concord_platform:
--   concord_find_billing_customer_org  the organization of a customer
--       reference, an exact match on (provider, reference), so a webhook
--       can only name the organization that owns the customer;
--   concord_list_billing_payment_states  the states of one status, for the
--       periodic grace check.
-- The function owner reads billing_customers and billing_payment_state
-- through two SELECT-only policies; it can write neither.
--
-- Expand only: two new tables, one policy and grant on an existing table
-- (billing_customers), five functions. The unique index on the customer
-- reference follows in 00046, built concurrently.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS billing_payment_state (
    org_id        uuid PRIMARY KEY REFERENCES organizations (id) ON DELETE CASCADE,
    status        text NOT NULL CHECK (status IN ('grace', 'restricted')),
    failed_at     timestamptz NOT NULL,
    previous_plan text NOT NULL DEFAULT '' CHECK (pg_catalog.octet_length(previous_plan) <= 32),
    restricted_at timestamptz,
    updated_at    timestamptz NOT NULL DEFAULT now(),
    CHECK ((status = 'restricted') = (restricted_at IS NOT NULL))
);

-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS billing_payment_state_status_idx ON billing_payment_state (status, org_id);

CREATE TABLE IF NOT EXISTS billing_webhook_events (
    provider    text NOT NULL CHECK (pg_catalog.octet_length(provider) BETWEEN 1 AND 32),
    event_id    text NOT NULL CHECK (pg_catalog.octet_length(event_id) BETWEEN 1 AND 255),
    received_at timestamptz NOT NULL,
    PRIMARY KEY (provider, event_id)
);

-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS billing_webhook_events_received_idx ON billing_webhook_events (received_at);

-- squawk-ignore prefer-robust-stmts
ALTER TABLE billing_payment_state ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE billing_payment_state FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing_payment_state
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

REVOKE ALL ON billing_payment_state FROM PUBLIC;
REVOKE ALL ON billing_webhook_events FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON billing_payment_state TO concord_app;
GRANT SELECT, INSERT, DELETE ON billing_webhook_events TO concord_platform;

-- The function owner may read the two tenant tables, never write them.
CREATE POLICY platform_billing_state_read ON billing_payment_state FOR SELECT TO concord_platform USING (true);
GRANT SELECT ON billing_payment_state TO concord_platform;
CREATE POLICY platform_billing_customer_read ON billing_customers FOR SELECT TO concord_platform USING (true);
GRANT SELECT ON billing_customers TO concord_platform;

-- The organization of a customer reference, or no row. Inside a tenant
-- transaction only that tenant's customer is visible.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_find_billing_customer_org(p_provider text, p_customer_ref text)
RETURNS uuid
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT c.org_id
    FROM public.billing_customers AS c
    WHERE c.provider = p_provider AND c.customer_ref = p_customer_ref
      AND (public.current_app_org_id() IS NULL OR c.org_id = public.current_app_org_id())
    ORDER BY c.org_id
    LIMIT 1
$fn$;
-- +goose StatementEnd

-- The states of one status, ordered by organization after p_after_org, as a
-- JSON array of {org_id, status, failed_at, previous_plan, restricted_at}.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_list_billing_payment_states(p_status text, p_after_org uuid, p_limit bigint)
RETURNS jsonb
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT COALESCE(jsonb_agg(page ORDER BY page.org_id), '[]'::jsonb)
    FROM (
        SELECT s.org_id, s.status, s.failed_at, s.previous_plan, s.restricted_at
        FROM public.billing_payment_state AS s
        WHERE s.status = p_status AND s.org_id > p_after_org
          AND (public.current_app_org_id() IS NULL OR s.org_id = public.current_app_org_id())
        ORDER BY s.org_id
        LIMIT p_limit
    ) AS page
$fn$;
-- +goose StatementEnd

-- Remembers an event ID; true when it was not there before.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_record_billing_event(p_provider text, p_event_id text, p_at timestamptz)
RETURNS boolean
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH inserted AS (
        INSERT INTO public.billing_webhook_events AS e (provider, event_id, received_at)
        VALUES (p_provider, p_event_id, p_at)
        ON CONFLICT (provider, event_id) DO NOTHING
        RETURNING 1
    )
    SELECT EXISTS (SELECT 1 FROM inserted)
$fn$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_has_billing_event(p_provider text, p_event_id text)
RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT EXISTS (
        SELECT 1 FROM public.billing_webhook_events AS e
        WHERE e.provider = p_provider AND e.event_id = p_event_id
    )
$fn$;
-- +goose StatementEnd

-- Forgets the IDs recorded before p_before; returns how many.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_prune_billing_events(p_before timestamptz)
RETURNS bigint
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH removed AS (
        DELETE FROM public.billing_webhook_events AS e WHERE e.received_at < p_before RETURNING 1
    )
    SELECT count(*) FROM removed
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_find_billing_customer_org(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_list_billing_payment_states(text, uuid, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_record_billing_event(text, text, timestamptz) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_has_billing_event(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_prune_billing_events(timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_find_billing_customer_org(text, text) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_list_billing_payment_states(text, uuid, bigint) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_record_billing_event(text, text, timestamptz) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_has_billing_event(text, text) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_prune_billing_events(timestamptz) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_find_billing_customer_org(text, text) OWNER TO concord_platform;
ALTER FUNCTION concord_list_billing_payment_states(text, uuid, bigint) OWNER TO concord_platform;
ALTER FUNCTION concord_record_billing_event(text, text, timestamptz) OWNER TO concord_platform;
ALTER FUNCTION concord_has_billing_event(text, text) OWNER TO concord_platform;
ALTER FUNCTION concord_prune_billing_events(timestamptz) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_prune_billing_events(timestamptz);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_has_billing_event(text, text);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_record_billing_event(text, text, timestamptz);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_list_billing_payment_states(text, uuid, bigint);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_find_billing_customer_org(text, text);
DROP POLICY IF EXISTS platform_billing_customer_read ON billing_customers;
REVOKE SELECT ON billing_customers FROM concord_platform;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS billing_webhook_events;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS billing_payment_state;
