-- Per-domain TLS certificates (ADR-022 addendum "Per-domain certificates",
-- docs/DNS.md "Edge certificates", ports.CertificateStore). Expand only: one
-- new tenant table with its index, row-level security and grants, one
-- SECURITY DEFINER function for the edge's cross-tenant work list, and the
-- grants of the platform role that function runs as. Nothing existing
-- changes; domains.tracking_certificate_ready keeps its column and its
-- meaning (the certificate of links.<domain> is serving), and the
-- automation writes it.
--
-- A row exists while a host (mta-sts., links., autoconfig. or
-- autodiscover.<domain>) is wanted, that is, while its CNAME to the
-- platform is verified. key_enc holds the private key sealed by the core's
-- KeyManager (associated data binds it to organization and host); the
-- database never sees it in clear. last_failure is a fixed classification,
-- never ACME text. lease_id and lease_until are the issuance lease that
-- keeps edge replicas from ordering the same host twice; an expired lease
-- is free.
--
-- Rows hang off their domain: deleting the domain (or its organization)
-- deletes the certificate and its key.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS domain_certificates (
    host            text PRIMARY KEY CHECK (pg_catalog.octet_length(host) BETWEEN 1 AND 253
                                            AND host = pg_catalog.lower(host)),
    org_id          uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    domain_id       uuid NOT NULL,
    purpose         text NOT NULL CHECK (purpose IN ('mta_sts', 'tracking', 'client_config')),
    chain_pem       text CHECK (chain_pem IS NULL OR pg_catalog.octet_length(chain_pem) BETWEEN 1 AND 65536),
    key_enc         bytea CHECK (key_enc IS NULL OR pg_catalog.octet_length(key_enc) > 0),
    not_before      timestamptz,
    not_after       timestamptz,
    issued_at       timestamptz,
    lease_id        text CHECK (lease_id IS NULL OR pg_catalog.octet_length(lease_id) BETWEEN 1 AND 64),
    lease_until     timestamptz,
    failures        integer NOT NULL DEFAULT 0 CHECK (failures >= 0),
    next_attempt_at timestamptz,
    last_failure    text CHECK (last_failure IS NULL OR last_failure IN (
                        'challenge_failed', 'acme_rate_limited', 'acme_unavailable', 'other')),
    created_at      timestamptz NOT NULL,
    -- A certificate is all or nothing: chain, sealed key and validity.
    CONSTRAINT domain_certificates_issued_together CHECK (
        (chain_pem IS NULL) = (key_enc IS NULL) AND (chain_pem IS NULL) = (not_after IS NULL)
        AND (chain_pem IS NULL) = (not_before IS NULL) AND (chain_pem IS NULL) = (issued_at IS NULL)),
    -- Pins the row to its domain's tenant (foreign-key checks bypass
    -- row-level security); the domain's deletion deletes the row.
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS domain_certificates_domain_idx ON domain_certificates (org_id, domain_id);
-- The edge's work list scans by expiry across tenants.
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS domain_certificates_work_idx ON domain_certificates (not_after NULLS FIRST, host);

-- Row-level security exactly like 00001 (the table is created in this
-- transaction, so nothing is blocked).
-- squawk-ignore prefer-robust-stmts
ALTER TABLE domain_certificates ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE domain_certificates FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON domain_certificates
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

GRANT SELECT, INSERT, UPDATE, DELETE ON domain_certificates TO concord_app;

-- Cross-tenant read for the work-list function only: concord_platform may
-- read the table, nothing else.
CREATE POLICY platform_work_read ON domain_certificates FOR SELECT TO concord_platform USING (true);
GRANT SELECT ON domain_certificates TO concord_platform;

-- The hosts that need an order at p_now across tenants (one tenant inside a
-- tenant transaction): no certificate yet, or one that expires at or before
-- p_renew_before; not in backoff and not leased. It returns host names and
-- expiry only, never a key.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_certificate_work(
    p_now timestamptz, p_renew_before timestamptz, p_limit bigint)
RETURNS SETOF domain_certificates
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT c.*
    FROM public.domain_certificates AS c
    WHERE (c.not_after IS NULL OR c.not_after <= p_renew_before)
      AND (c.next_attempt_at IS NULL OR c.next_attempt_at <= p_now)
      AND (c.lease_id IS NULL OR c.lease_until <= p_now)
      AND (public.current_app_org_id() IS NULL OR c.org_id = public.current_app_org_id())
    ORDER BY c.not_after NULLS FIRST, c.host
    LIMIT p_limit
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_certificate_work(timestamptz, timestamptz, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_certificate_work(timestamptz, timestamptz, bigint) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_certificate_work(timestamptz, timestamptz, bigint) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_certificate_work(timestamptz, timestamptz, bigint);
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS domain_certificates;
