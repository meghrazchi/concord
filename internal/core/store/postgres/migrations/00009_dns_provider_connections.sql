-- Customer DNS provider connections (ADR-016 and its 2026-12-06 addendum,
-- PLAN.md §3 block 11, docs/DNS.md §2 "Write modes",
-- ports.DNSConnectionStore). Expand-only: one new tenant table with its
-- index, row-level security and grants, and the per-domain apply lease
-- table. Nothing existing changes.
--
-- One connection per domain. credentials_enc holds the provider credentials
-- envelope-encrypted by the core's KeyManager (associated data binds it to
-- org, connection and provider); the database never sees them in clear.
-- last_error_code is a fixed classification, never provider text. The table
-- is under the same tenant_isolation policy as 00001: only concord_app
-- reaches it, inside a tenant transaction; no platform role is granted.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS dns_provider_connections (
    id                 uuid PRIMARY KEY,
    org_id             uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    domain_id          uuid NOT NULL,
    provider           text NOT NULL CHECK (provider ~ '^[a-z0-9_]{1,32}$'),
    zone_name          text NOT NULL CHECK (pg_catalog.octet_length(zone_name) BETWEEN 1 AND 253
                                            AND zone_name = pg_catalog.lower(zone_name)),
    credentials_enc    bytea NOT NULL CHECK (pg_catalog.octet_length(credentials_enc) > 0),
    status             text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'failing')),
    last_error_code    text CHECK (last_error_code IN (
                           'auth_failed', 'zone_not_found', 'rate_limited', 'timeout',
                           'provider_unavailable', 'change_rejected', 'change_incomplete',
                           'partially_applied')),
    last_applied_at    timestamptz,
    created_at         timestamptz NOT NULL,
    updated_at         timestamptz NOT NULL,
    -- One connection per domain. Keyed with org_id (a domain belongs to one
    -- organization, so this is the same rule) because a unique check runs
    -- before the foreign key: on domain_id alone, another tenant's insert
    -- for this domain would fail with a conflict and reveal that the domain
    -- exists and is connected, instead of failing the tenant-pinning key.
    CONSTRAINT dns_provider_connections_domain_key UNIQUE (org_id, domain_id),
    CONSTRAINT dns_provider_connections_error_matches_status
        CHECK ((status = 'active') = (last_error_code IS NULL)),
    -- Pins the connection to its domain's tenant (foreign-key checks bypass
    -- row-level security).
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS dns_provider_connections_org_created_idx
    ON dns_provider_connections (org_id, created_at DESC, id DESC);

-- Row-level security exactly like 00001 (the table is created in this
-- transaction, so nothing is blocked). goose runs the whole Up section in
-- one transaction, which squawk cannot see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE dns_provider_connections ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE dns_provider_connections FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON dns_provider_connections
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- Privileges: DML only for concord_app, like the 00001 tenant tables.
GRANT SELECT, INSERT, UPDATE, DELETE ON dns_provider_connections TO concord_app;

-- Apply leases serialize DNS plan applies per domain across replicas: an
-- apply writes to the provider zone only while it holds the domain's
-- unexpired lease. Keyed by the domain, not the connection, so a
-- replacement connection cannot apply next to an apply still running with
-- the connection it replaced. An expired lease (a crashed replica) is taken
-- over.
CREATE TABLE IF NOT EXISTS dns_apply_leases (
    org_id     uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    domain_id  uuid NOT NULL,
    holder     text NOT NULL CHECK (pg_catalog.octet_length(holder) BETWEEN 1 AND 64),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (org_id, domain_id),
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE
);
-- squawk-ignore prefer-robust-stmts
ALTER TABLE dns_apply_leases ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE dns_apply_leases FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON dns_apply_leases
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
GRANT SELECT, INSERT, UPDATE, DELETE ON dns_apply_leases TO concord_app;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS dns_apply_leases;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS dns_provider_connections;
