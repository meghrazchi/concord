-- Customer outbound webhooks (PLAN.md §3 block 10, docs/API.md §5,
-- ports.WebhookStore). Expand-only: two new tables, their indexes, policies,
-- one SECURITY DEFINER claim function and grants. Nothing existing changes.
--
-- webhook_endpoints adds failing_since (start of the current failure run,
-- used to disable an endpoint failing for 72 h). webhook_deliveries adds
-- event_id (X-Concord-Event-Id); next_retry_at is both the due time and the
-- claim lease. Both tables are under the same tenant_isolation policy as
-- 00001; the dispatcher claims across tenants only through
-- concord_claim_webhook_deliveries, owned by concord_platform.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS webhook_endpoints (
    id                  uuid PRIMARY KEY,
    org_id              uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    url                 text NOT NULL CHECK (pg_catalog.octet_length(url) BETWEEN 1 AND 2048),
    events              text[] NOT NULL CHECK (
                            pg_catalog.cardinality(events) > 0
                            AND events <@ ARRAY[
                                'email.queued', 'email.sent', 'email.delivered', 'email.deferred', 'email.bounced',
                                'email.complained', 'email.unsubscribed', 'email.opened', 'email.clicked',
                                'email.inbound_parsed', 'domain.verified', 'domain.dns_degraded',
                                'sending.paused', 'sending.resumed']::text[]),
    signing_secret_enc  bytea NOT NULL CHECK (pg_catalog.octet_length(signing_secret_enc) > 0),
    is_active           boolean NOT NULL DEFAULT true,
    disabled_reason     text,
    failing_since       timestamptz,
    created_at          timestamptz NOT NULL,
    -- Target of the composite foreign key that pins deliveries to the
    -- endpoint's tenant (foreign-key checks bypass row-level security).
    CONSTRAINT webhook_endpoints_org_id_id_key UNIQUE (org_id, id)
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS webhook_endpoints_org_created_idx ON webhook_endpoints (org_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS webhook_deliveries (
    id                  uuid PRIMARY KEY,
    org_id              uuid NOT NULL,
    endpoint_id         uuid NOT NULL,
    event_id            uuid NOT NULL,
    event_type          text NOT NULL CHECK (event_type IN (
                            'email.queued', 'email.sent', 'email.delivered', 'email.deferred', 'email.bounced',
                            'email.complained', 'email.unsubscribed', 'email.opened', 'email.clicked',
                            'email.inbound_parsed', 'domain.verified', 'domain.dns_degraded',
                            'sending.paused', 'sending.resumed')),
    payload_json        jsonb NOT NULL CHECK (pg_catalog.jsonb_typeof(payload_json) = 'object'),
    status              text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivered', 'retrying', 'dlq')),
    attempts            bigint NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_http_code      bigint CHECK (last_http_code BETWEEN 100 AND 999),
    next_retry_at       timestamptz,
    created_at          timestamptz NOT NULL,
    CONSTRAINT webhook_deliveries_due_has_time CHECK (status NOT IN ('pending', 'retrying') OR next_retry_at IS NOT NULL),
    FOREIGN KEY (org_id, endpoint_id) REFERENCES webhook_endpoints (org_id, id) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS webhook_deliveries_org_endpoint_created_idx
    ON webhook_deliveries (org_id, endpoint_id, created_at DESC, id DESC);
-- The dispatcher's claim: only rows still waiting for an attempt.
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS webhook_deliveries_due_idx
    ON webhook_deliveries (next_retry_at, id) WHERE status IN ('pending', 'retrying');

-- Row-level security exactly like 00001 (the indexes above are on tables
-- created in this transaction, so they block nothing). goose runs the whole
-- Up section in one transaction, which squawk cannot see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE webhook_endpoints ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE webhook_endpoints FORCE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE webhook_deliveries ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE webhook_deliveries FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON webhook_endpoints
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY tenant_isolation ON webhook_deliveries
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- Narrow cross-tenant access for the claim function below.
CREATE POLICY platform_claim_read ON webhook_deliveries FOR SELECT TO concord_platform USING (true);
CREATE POLICY platform_claim_update ON webhook_deliveries FOR UPDATE TO concord_platform
    USING (true) WITH CHECK (true);

-- Webhook dispatcher claim across tenants (one tenant inside a tenant
-- transaction): due rows, earliest first, skipping rows another dispatcher
-- holds; the lease is the new next_retry_at.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_claim_webhook_deliveries(p_now timestamptz, p_lease_until timestamptz, p_limit bigint)
RETURNS SETOF webhook_deliveries
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH due AS (
        SELECT d.id
        FROM public.webhook_deliveries AS d
        WHERE d.status IN ('pending', 'retrying')
          AND d.next_retry_at <= p_now
          AND (public.current_app_org_id() IS NULL OR d.org_id = public.current_app_org_id())
        ORDER BY d.next_retry_at, d.id
        LIMIT p_limit
        FOR UPDATE SKIP LOCKED
    )
    UPDATE public.webhook_deliveries AS d
    SET attempts = d.attempts + 1, next_retry_at = p_lease_until
    FROM due
    WHERE d.id = due.id
    RETURNING d.*
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_claim_webhook_deliveries(timestamptz, timestamptz, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_claim_webhook_deliveries(timestamptz, timestamptz, bigint) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_claim_webhook_deliveries(timestamptz, timestamptz, bigint) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- Privileges: DML only for concord_app, like the 00001 tenant tables.
GRANT SELECT, INSERT, UPDATE, DELETE ON webhook_endpoints, webhook_deliveries TO concord_app;
GRANT SELECT, UPDATE ON webhook_deliveries TO concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_claim_webhook_deliveries(timestamptz, timestamptz, bigint);
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS webhook_deliveries;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS webhook_endpoints;
