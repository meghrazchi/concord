-- Domain claim rules (PLAN.md Phase 6, docs/DNS.md "Domain claiming"):
--
--   * domains gains the state the rules need: ownership_inherited (the
--     domain is a subdomain that took its ownership from a verified parent),
--     ownership_missing_since (when the drift loop first found the ownership
--     record gone; the domain is paused 72 h later) and paused_reason (why
--     the platform paused it, empty for a pause the customer asked for).
--   * domain_claims: a second organization's claim on a name that another
--     organization added but never verified. domains_name_key stays what it
--     is, so a name belongs to one organization at a time; a claim is only
--     a token to publish. When it verifies, the core removes the unverified
--     domain and creates the claimer's own.
--   * domain_disputes: an organization's dispute of a verified domain, with
--     the fresh token it publishes as evidence and the staff decision.
--
-- Both new tables are tenant tables (org_id, forced row-level security,
-- ON DELETE CASCADE with the organization). Staff and the release job work
-- across organizations only through SECURITY DEFINER functions owned by
-- concord_platform (ADR-003 addendum), each limited to one narrow read or
-- delete; the tenant policies of concord_app are unchanged.
--
-- The webhook event checks (00002) gain the three events of these rules.
-- The old checks are replaced by wider ones added NOT VALID: every existing
-- row passes them (the old values are a subset), so nothing is scanned
-- under a lock.
--
-- Expand only: three constant-default or nullable columns, two new tables,
-- four functions and two widened checks.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

ALTER TABLE domains ADD COLUMN IF NOT EXISTS ownership_inherited boolean NOT NULL DEFAULT false;
ALTER TABLE domains ADD COLUMN IF NOT EXISTS ownership_missing_since timestamptz;
ALTER TABLE domains ADD COLUMN IF NOT EXISTS paused_reason text NOT NULL DEFAULT ''
    CHECK (pg_catalog.octet_length(paused_reason) <= 32);

CREATE TABLE IF NOT EXISTS domain_claims (
    id         uuid PRIMARY KEY,
    org_id     uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    name       citext NOT NULL CHECK (pg_catalog.octet_length(name::text) BETWEEN 1 AND 253),
    token      text NOT NULL CHECK (pg_catalog.octet_length(token) BETWEEN 16 AND 64),
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    CONSTRAINT domain_claims_org_name_key UNIQUE (org_id, name)
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS domain_claims_expires_idx ON domain_claims (expires_at, id);

CREATE TABLE IF NOT EXISTS domain_disputes (
    id                 uuid PRIMARY KEY,
    org_id             uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    name               citext NOT NULL CHECK (pg_catalog.octet_length(name::text) BETWEEN 1 AND 253),
    contact            text NOT NULL CHECK (pg_catalog.octet_length(contact) BETWEEN 1 AND 1000),
    token              text NOT NULL CHECK (pg_catalog.octet_length(token) BETWEEN 16 AND 64),
    status             text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'transferred', 'rejected')),
    created_at         timestamptz NOT NULL,
    resolved_at        timestamptz,
    resolved_by        text NOT NULL DEFAULT '' CHECK (pg_catalog.octet_length(resolved_by) <= 64),
    resolution_reason  text NOT NULL DEFAULT '' CHECK (pg_catalog.octet_length(resolution_reason) <= 2000),
    resolution_ticket  text NOT NULL DEFAULT '' CHECK (pg_catalog.octet_length(resolution_ticket) <= 64),
    CONSTRAINT domain_disputes_resolved_has_time CHECK (status = 'open' OR resolved_at IS NOT NULL)
);
-- One open dispute per organization and name; resolved ones stay as history.
-- squawk-ignore require-concurrent-index-creation
CREATE UNIQUE INDEX IF NOT EXISTS domain_disputes_open_key ON domain_disputes (org_id, name) WHERE status = 'open';
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS domain_disputes_status_idx ON domain_disputes (status, created_at, id);

-- Row-level security exactly like 00001 (the tables are created in this
-- transaction, so nothing is blocked). goose runs the whole Up section in
-- one transaction, which squawk cannot see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE domain_claims ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE domain_claims FORCE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE domain_disputes ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE domain_disputes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON domain_claims
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY tenant_isolation ON domain_disputes
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- Cross-tenant access of the functions below only: concord_platform may
-- read disputes and delete expired claims, nothing else.
CREATE POLICY platform_dispute_read ON domain_disputes FOR SELECT TO concord_platform USING (true);
CREATE POLICY platform_claim_expire ON domain_claims FOR DELETE TO concord_platform USING (true);
CREATE POLICY platform_claim_read ON domain_claims FOR SELECT TO concord_platform USING (true);

REVOKE ALL ON domain_claims FROM PUBLIC;
REVOKE ALL ON domain_disputes FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON domain_claims TO concord_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON domain_disputes TO concord_app;
GRANT SELECT ON domain_disputes TO concord_platform;
GRANT SELECT, DELETE ON domain_claims TO concord_platform;

-- Domains that never became active and were added before p_cutoff, oldest
-- first, across tenants (inside a tenant transaction: that tenant only).
-- It only reads; the release job deletes each through its own tenant
-- transaction.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_unverified_domains(p_cutoff timestamptz, p_limit bigint)
RETURNS TABLE (org_id uuid, id uuid)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT d.org_id, d.id
    FROM public.domains AS d
    WHERE d.verified_at IS NULL
      AND d.status <> 'suspended'
      AND d.created_at < p_cutoff
      AND (public.current_app_org_id() IS NULL OR d.org_id = public.current_app_org_id())
    ORDER BY d.created_at, d.id
    LIMIT p_limit
$fn$;
-- +goose StatementEnd

-- Deletes claims that expired at or before p_now (at most p_limit) and
-- returns how many it deleted. No row locks: concord_platform may only
-- SELECT and DELETE, and two replicas deleting the same claim just delete it
-- once (the second delete finds the row gone).
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_expire_domain_claims(p_now timestamptz, p_limit bigint)
RETURNS bigint
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH due AS (
        SELECT c.id
        FROM public.domain_claims AS c
        WHERE c.expires_at <= p_now
          AND (public.current_app_org_id() IS NULL OR c.org_id = public.current_app_org_id())
        ORDER BY c.expires_at, c.id
        LIMIT p_limit
    ),
    removed AS (
        DELETE FROM public.domain_claims AS c USING due WHERE c.id = due.id RETURNING 1
    )
    SELECT pg_catalog.count(*) FROM removed
$fn$;
-- +goose StatementEnd

-- The disputes of every organization for the staff console: optionally
-- one status, ordered by creation time then id, after the cursor.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_list_domain_disputes(
    p_status text, p_after_created timestamptz, p_after_id uuid, p_limit bigint)
RETURNS SETOF domain_disputes
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT q.*
    FROM public.domain_disputes AS q
    WHERE (p_status = '' OR q.status = p_status)
      AND (q.created_at, q.id) > (p_after_created, p_after_id)
      AND (public.current_app_org_id() IS NULL OR q.org_id = public.current_app_org_id())
    ORDER BY q.created_at, q.id
    LIMIT p_limit
$fn$;
-- +goose StatementEnd

-- One dispute by id, whichever organization opened it.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_get_domain_dispute(p_id uuid)
RETURNS SETOF domain_disputes
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT q.*
    FROM public.domain_disputes AS q
    WHERE q.id = p_id
      AND (public.current_app_org_id() IS NULL OR q.org_id = public.current_app_org_id())
    LIMIT 1
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_unverified_domains(timestamptz, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_expire_domain_claims(timestamptz, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_list_domain_disputes(text, timestamptz, uuid, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_get_domain_dispute(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_unverified_domains(timestamptz, bigint) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_expire_domain_claims(timestamptz, bigint) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_list_domain_disputes(text, timestamptz, uuid, bigint) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_get_domain_dispute(uuid) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_unverified_domains(timestamptz, bigint) OWNER TO concord_platform;
ALTER FUNCTION concord_expire_domain_claims(timestamptz, bigint) OWNER TO concord_platform;
ALTER FUNCTION concord_list_domain_disputes(text, timestamptz, uuid, bigint) OWNER TO concord_platform;
ALTER FUNCTION concord_get_domain_dispute(uuid) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- The webhook event checks gain domain.released, domain.taken_over and
-- domain.ownership_lost. The replacements are supersets of the dropped
-- checks, so no guarantee is lost.
-- squawk-ignore prefer-robust-stmts, ban-drop-constraint
ALTER TABLE webhook_endpoints DROP CONSTRAINT IF EXISTS webhook_endpoints_events_check;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE webhook_endpoints ADD CONSTRAINT webhook_endpoints_events_check CHECK (
    pg_catalog.cardinality(events) > 0
    AND events <@ ARRAY[
        'email.queued', 'email.sent', 'email.delivered', 'email.deferred', 'email.bounced',
        'email.complained', 'email.unsubscribed', 'email.opened', 'email.clicked',
        'email.inbound_parsed', 'domain.verified', 'domain.dns_degraded',
        'domain.released', 'domain.taken_over', 'domain.ownership_lost',
        'sending.paused', 'sending.resumed']::text[]) NOT VALID;
-- squawk-ignore prefer-robust-stmts, ban-drop-constraint
ALTER TABLE webhook_deliveries DROP CONSTRAINT IF EXISTS webhook_deliveries_event_type_check;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE webhook_deliveries ADD CONSTRAINT webhook_deliveries_event_type_check CHECK (event_type IN (
    'email.queued', 'email.sent', 'email.delivered', 'email.deferred', 'email.bounced',
    'email.complained', 'email.unsubscribed', 'email.opened', 'email.clicked',
    'email.inbound_parsed', 'domain.verified', 'domain.dns_degraded',
    'domain.released', 'domain.taken_over', 'domain.ownership_lost',
    'sending.paused', 'sending.resumed')) NOT VALID;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore prefer-robust-stmts, ban-drop-constraint
ALTER TABLE webhook_deliveries DROP CONSTRAINT IF EXISTS webhook_deliveries_event_type_check;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE webhook_deliveries ADD CONSTRAINT webhook_deliveries_event_type_check CHECK (event_type IN (
    'email.queued', 'email.sent', 'email.delivered', 'email.deferred', 'email.bounced',
    'email.complained', 'email.unsubscribed', 'email.opened', 'email.clicked',
    'email.inbound_parsed', 'domain.verified', 'domain.dns_degraded',
    'sending.paused', 'sending.resumed')) NOT VALID;
-- squawk-ignore prefer-robust-stmts, ban-drop-constraint
ALTER TABLE webhook_endpoints DROP CONSTRAINT IF EXISTS webhook_endpoints_events_check;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE webhook_endpoints ADD CONSTRAINT webhook_endpoints_events_check CHECK (
    pg_catalog.cardinality(events) > 0
    AND events <@ ARRAY[
        'email.queued', 'email.sent', 'email.delivered', 'email.deferred', 'email.bounced',
        'email.complained', 'email.unsubscribed', 'email.opened', 'email.clicked',
        'email.inbound_parsed', 'domain.verified', 'domain.dns_degraded',
        'sending.paused', 'sending.resumed']::text[]) NOT VALID;
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_get_domain_dispute(uuid);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_list_domain_disputes(text, timestamptz, uuid, bigint);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_expire_domain_claims(timestamptz, bigint);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_unverified_domains(timestamptz, bigint);
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS domain_disputes;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS domain_claims;
-- squawk-ignore ban-drop-column
ALTER TABLE domains DROP COLUMN IF EXISTS paused_reason;
-- squawk-ignore ban-drop-column
ALTER TABLE domains DROP COLUMN IF EXISTS ownership_missing_since;
-- squawk-ignore ban-drop-column
ALTER TABLE domains DROP COLUMN IF EXISTS ownership_inherited;
