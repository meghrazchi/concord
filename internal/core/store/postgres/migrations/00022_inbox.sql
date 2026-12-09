-- Inbox desired state (docs/INBOX.md, PLAN.md Phase 4, ports.InboxStore):
-- per-domain inbound settings, mailboxes, aliases and inbound routes. The
-- Mail Core owns these rows (ADR-013); concord-inbox reconciles Stalwart to
-- them through InboxSyncService and never reaches the database.
--
-- Expand only: five new tenant tables with their indexes, row-level
-- security and grants, and one SECURITY DEFINER function for the
-- reconciler's cross-tenant domain list. Nothing existing changes. The
-- tables are new and empty, so their indexes are created with them, in
-- this transaction; the function's supporting index is built concurrently
-- in 00023.
--
-- inbox_addresses is the per-domain address claim shared by mailboxes and
-- aliases: a mailbox or an alias first inserts its local part there (the
-- catch-all alias claims "*"), so two writers can never take the same
-- address, whichever table they write. Mailboxes and aliases reference
-- their claim; the store deletes the row and then its claim in one
-- transaction.
--
-- owner_user_id names a console user (a platform row); it has no foreign
-- key, like the other tenant references to users outside org_members, so a
-- tenant write never depends on reading the platform users table.
-- secret_enc is the route signing secret envelope-encrypted by the core's
-- KeyManager (associated data binds it to org and route); the database
-- never sees it in clear.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS inbound_settings (
    org_id     uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    domain_id  uuid NOT NULL,
    enabled    boolean NOT NULL,
    shard      text NOT NULL CHECK (shard ~ '^[a-z0-9-]{1,32}$'),
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (org_id, domain_id),
    -- Pins the settings to the domain's tenant (foreign-key checks bypass
    -- row-level security).
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS inbox_addresses (
    org_id     uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    domain_id  uuid NOT NULL,
    local_part text NOT NULL CHECK (
                   local_part = '*'
                   OR (local_part ~ '^[a-z0-9._+-]{1,64}$'
                       AND local_part !~ '^\.' AND local_part !~ '\.$' AND pg_catalog.strpos(local_part, '..') = 0)),
    owner_kind text NOT NULL CHECK (owner_kind IN ('mailbox', 'alias')),
    owner_id   uuid NOT NULL,
    PRIMARY KEY (org_id, domain_id, local_part),
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS mailboxes (
    id            uuid PRIMARY KEY,
    org_id        uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    domain_id     uuid NOT NULL,
    local_part    text NOT NULL CHECK (local_part <> '*'),
    quota_bytes   bigint NOT NULL CHECK (quota_bytes BETWEEN 1048576 AND 1099511627776),
    owner_user_id uuid,
    active        boolean NOT NULL,
    status        text NOT NULL CHECK (status IN ('provisioning', 'active', 'failed')),
    status_reason text CHECK (status_reason IN ('rejected', 'conflict', 'unavailable')),
    created_at    timestamptz NOT NULL,
    updated_at    timestamptz NOT NULL,
    CONSTRAINT mailboxes_reason_matches_status CHECK ((status = 'failed') = (status_reason IS NOT NULL)),
    CONSTRAINT mailboxes_address_key UNIQUE (org_id, domain_id, local_part),
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE,
    FOREIGN KEY (org_id, domain_id, local_part)
        REFERENCES inbox_addresses (org_id, domain_id, local_part) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS mailboxes_domain_created_idx
    ON mailboxes (org_id, domain_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS aliases (
    id         uuid PRIMARY KEY,
    org_id     uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    domain_id  uuid NOT NULL,
    local_part text NOT NULL,
    targets    text[] NOT NULL CHECK (pg_catalog.cardinality(targets) BETWEEN 1 AND 20),
    created_at timestamptz NOT NULL,
    CONSTRAINT aliases_address_key UNIQUE (org_id, domain_id, local_part),
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE,
    FOREIGN KEY (org_id, domain_id, local_part)
        REFERENCES inbox_addresses (org_id, domain_id, local_part) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS aliases_domain_created_idx
    ON aliases (org_id, domain_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS inbound_routes (
    id            uuid PRIMARY KEY,
    org_id        uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    domain_id     uuid NOT NULL,
    pattern       text NOT NULL CHECK (
                      pattern ~ '^[a-z0-9._+*-]{1,64}$'
                      AND pg_catalog.length(pattern) - pg_catalog.length(pg_catalog.replace(pattern, '*', '')) <= 1
                      AND pattern !~ '^\.' AND pattern !~ '\.$' AND pg_catalog.strpos(pattern, '..') = 0),
    webhook_url   text NOT NULL CHECK (pg_catalog.octet_length(webhook_url) BETWEEN 9 AND 2048
                                       AND webhook_url ~ '^https://'),
    strip_replies boolean NOT NULL,
    secret_enc    bytea NOT NULL CHECK (pg_catalog.octet_length(secret_enc) > 0),
    created_at    timestamptz NOT NULL,
    -- Keyed with org_id, so another tenant's pattern can never collide
    -- with (and so reveal) this one.
    CONSTRAINT inbound_routes_pattern_key UNIQUE (org_id, domain_id, pattern),
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS inbound_routes_domain_created_idx
    ON inbound_routes (org_id, domain_id, created_at DESC, id DESC);

-- Row-level security exactly like 00001 (the tables are created in this
-- transaction, so this blocks nothing). goose runs the whole Up section in
-- one transaction, which squawk cannot see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE inbound_settings ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE inbound_settings FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON inbound_settings
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
-- squawk-ignore prefer-robust-stmts
ALTER TABLE inbox_addresses ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE inbox_addresses FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON inbox_addresses
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
-- squawk-ignore prefer-robust-stmts
ALTER TABLE mailboxes ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE mailboxes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON mailboxes
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
-- squawk-ignore prefer-robust-stmts
ALTER TABLE aliases ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE aliases FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON aliases
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
-- squawk-ignore prefer-robust-stmts
ALTER TABLE inbound_routes ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE inbound_routes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON inbound_routes
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- Privileges: only what the store needs. Settings are upserted, never
-- deleted; aliases and routes never change once stored.
REVOKE ALL ON inbound_settings, inbox_addresses, mailboxes, aliases, inbound_routes FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE ON inbound_settings TO concord_app;
GRANT SELECT, INSERT, DELETE ON inbox_addresses, aliases, inbound_routes TO concord_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON mailboxes TO concord_app;

-- Cross-tenant access for the reconciler's domain list only, like 00003:
-- concord_platform may read which domains are enabled on which shard,
-- nothing else of the inbox (domains it already reads).
CREATE POLICY platform_inbox_read ON inbound_settings FOR SELECT TO concord_platform USING (true);
GRANT SELECT (org_id, domain_id, enabled, shard) ON inbound_settings TO concord_platform;

-- The domains with inbound mail enabled on one shard, across tenants (one
-- tenant inside a tenant transaction), by domain ID after p_after, at most
-- 1000. It changes nothing.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_inbound_domains(p_shard text, p_after uuid, p_limit bigint)
RETURNS SETOF domains
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT d.*
    FROM public.inbound_settings AS s
    JOIN public.domains AS d ON d.org_id = s.org_id AND d.id = s.domain_id
    WHERE s.enabled
      AND s.shard = p_shard
      AND s.domain_id > p_after
      AND (public.current_app_org_id() IS NULL OR s.org_id = public.current_app_org_id())
    ORDER BY s.domain_id
    LIMIT LEAST(GREATEST(p_limit, 0), 1000)
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_inbound_domains(text, uuid, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_inbound_domains(text, uuid, bigint) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_inbound_domains(text, uuid, bigint) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_inbound_domains(text, uuid, bigint);
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS inbound_routes;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS aliases;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS mailboxes;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS inbox_addresses;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS inbound_settings;
