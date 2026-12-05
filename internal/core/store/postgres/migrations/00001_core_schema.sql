-- Mail Core schema v0.1 (PLAN.md §3, ADR-003, ADR-021).
--
-- Roles: the role running this migration (concord_migrator in deployments)
-- owns every object. concord_app is the runtime role: DML only, never the
-- owner, never BYPASSRLS. concord_platform is a NOLOGIN role that owns the
-- few SECURITY DEFINER functions that must cross tenants; it has narrow
-- policies instead of BYPASSRLS. Roles are cluster-wide, so they are created
-- when missing and never dropped by a migration.
--
-- Every tenant table has ENABLE and FORCE ROW LEVEL SECURITY and the
-- tenant_isolation policy on current_app_org_id(), which the driver sets per
-- transaction with set_config('app.current_org_id', <uuid>, true).

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';
-- A CREATEROLE (non-superuser) migrator may SET ROLE to the roles it creates,
-- which ALTER FUNCTION ... OWNER TO concord_platform requires.
SET createrole_self_grant = 'set';

CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE EXTENSION IF NOT EXISTS citext;

-- +goose StatementBegin
DO $roles$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'concord_app') THEN
        CREATE ROLE concord_app NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'concord_platform') THEN
        CREATE ROLE concord_platform NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION;
    END IF;
    -- Fail closed: row-level security means nothing for a role that bypasses it.
    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_roles
        WHERE rolname IN ('concord_app', 'concord_platform') AND (rolsuper OR rolbypassrls)
    ) THEN
        RAISE EXCEPTION 'concord_app and concord_platform must not be SUPERUSER or BYPASSRLS';
    END IF;
    IF NOT pg_catalog.pg_has_role(current_user, 'concord_platform', 'SET') THEN
        EXECUTE pg_catalog.format('GRANT concord_platform TO %I', current_user);
    END IF;
END
$roles$;
-- +goose StatementEnd

-- Tenant of the current transaction; NULL when unset, so RLS hides every
-- tenant row by default.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION current_app_org_id() RETURNS uuid
LANGUAGE sql STABLE PARALLEL SAFE
AS $fn$
    SELECT NULLIF(pg_catalog.current_setting('app.current_org_id', true), '')::uuid
$fn$;
-- +goose StatementEnd

CREATE TABLE IF NOT EXISTS organizations (
    id                uuid PRIMARY KEY,
    slug              citext NOT NULL,
    name              text NOT NULL,
    trust_tier        text NOT NULL DEFAULT 'probation'
                      CHECK (trust_tier IN ('probation', 'verified', 'enterprise_dedicated', 'suspended')),
    daily_send_quota  bigint NOT NULL DEFAULT 2000 CHECK (daily_send_quota >= 0),
    created_at        timestamptz NOT NULL,
    CONSTRAINT organizations_slug_key UNIQUE (slug)
);

CREATE TABLE IF NOT EXISTS credentials (
    id                uuid PRIMARY KEY,
    org_id            uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    name              text NOT NULL,
    kind              text NOT NULL CHECK (kind IN ('live', 'test', 'smtp', 'mcp')),
    key_id            text NOT NULL,
    secret_hash       text NOT NULL,
    scopes            text[] NOT NULL DEFAULT '{}',
    domain_id         uuid,
    allowed_from      citext,
    created_at        timestamptz NOT NULL,
    last_used_at      timestamptz,
    revoked_at        timestamptz,
    CONSTRAINT credentials_key_id_key UNIQUE (key_id)
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS credentials_org_created_idx ON credentials (org_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS domains (
    id                uuid PRIMARY KEY,
    org_id            uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    name              citext NOT NULL,
    status            text NOT NULL DEFAULT 'pending'
                      CHECK (status IN ('pending', 'active', 'degraded_dns', 'paused', 'suspended')),
    verify_token      text NOT NULL,
    dkim_selector     text NOT NULL,
    created_at        timestamptz NOT NULL,
    verified_at       timestamptz,
    CONSTRAINT domains_name_key UNIQUE (name),
    -- Target of the composite foreign keys that pin child rows to the
    -- domain's tenant (foreign-key checks bypass row-level security).
    CONSTRAINT domains_org_id_id_key UNIQUE (org_id, id)
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS domains_org_created_idx ON domains (org_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS dns_checks (
    org_id            uuid NOT NULL,
    domain_id         uuid NOT NULL,
    position          bigint NOT NULL CHECK (position >= 0),
    purpose           text NOT NULL,
    record_type       text NOT NULL,
    name              text NOT NULL,
    value             text NOT NULL,
    priority          bigint NOT NULL CHECK (priority BETWEEN 0 AND 65535),
    ttl               bigint NOT NULL CHECK (ttl BETWEEN 0 AND 4294967295),
    required          boolean NOT NULL,
    status            text NOT NULL CHECK (status IN ('pending', 'verified', 'missing', 'mismatch', 'error')),
    observed          text[] NOT NULL DEFAULT '{}',
    fix               text NOT NULL,
    checked_at        timestamptz,
    PRIMARY KEY (org_id, domain_id, position),
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS dkim_keys (
    org_id              uuid NOT NULL,
    domain_id           uuid NOT NULL,
    selector            text NOT NULL CHECK (selector <> ''),
    algorithm           text NOT NULL CHECK (algorithm IN ('rsa-sha256', 'ed25519-sha256')),
    public_key          bytea NOT NULL CHECK (pg_catalog.octet_length(public_key) > 0),
    private_key_sealed  bytea NOT NULL CHECK (pg_catalog.octet_length(private_key_sealed) > 0),
    status              text NOT NULL CHECK (status IN ('pending', 'active', 'retired')),
    created_at          timestamptz NOT NULL,
    PRIMARY KEY (org_id, domain_id, selector, algorithm),
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE
);

-- org_id NULL marks a platform-wide entry; domain_id stays NULL for every row
-- the v0.1 ports write (ports.SuppressionStore).
CREATE TABLE IF NOT EXISTS suppression_list (
    id                uuid PRIMARY KEY,
    org_id            uuid REFERENCES organizations (id) ON DELETE CASCADE,
    domain_id         uuid,
    email             citext NOT NULL CHECK (email <> ''),
    reason            text NOT NULL
                      CHECK (reason IN ('hard_bounce', 'complaint', 'unsubscribed', 'virus_sender', 'manual')),
    stream            text NOT NULL DEFAULT 'all' CHECK (stream IN ('all', 'transactional', 'marketing')),
    source_detail     text,
    created_at        timestamptz NOT NULL,
    CONSTRAINT suppression_list_scope_key UNIQUE NULLS NOT DISTINCT (org_id, domain_id, email, stream),
    CONSTRAINT suppression_list_platform_rows CHECK (org_id IS NOT NULL OR (stream = 'all' AND domain_id IS NULL)),
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS suppression_list_org_created_idx ON suppression_list (org_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS messages (
    id                uuid PRIMARY KEY,
    org_id            uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    domain_id         uuid,
    credential_id     uuid,
    stream            text NOT NULL CHECK (stream IN ('transactional', 'marketing')),
    source            text CHECK (source IN ('rest', 'smtp', 'mcp', 'webmail', 'scheduler')),
    idempotency_key   text,
    from_address      citext NOT NULL,
    subject_sha256    bytea,
    tags              text[] NOT NULL DEFAULT '{}',
    size_bytes        bigint NOT NULL CHECK (size_bytes >= 0),
    blob_key          text,
    created_at        timestamptz NOT NULL,
    CONSTRAINT messages_org_id_id_key UNIQUE (org_id, id)
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS messages_org_created_idx ON messages (org_id, created_at DESC, id DESC);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS messages_org_idem_idx ON messages (org_id, idempotency_key) WHERE idempotency_key IS NOT NULL;

CREATE TABLE IF NOT EXISTS message_recipients (
    org_id            uuid NOT NULL,
    message_id        uuid NOT NULL,
    position          bigint NOT NULL CHECK (position >= 0),
    email             citext NOT NULL,
    recipient_type    text NOT NULL CHECK (recipient_type IN ('to', 'cc', 'bcc', 'envelope')),
    status            text NOT NULL DEFAULT 'queued'
                      CHECK (status IN ('queued', 'sent', 'delivered', 'deferred', 'bounced', 'complained', 'suppressed', 'rejected')),
    last_smtp_code    bigint,
    last_event_at     timestamptz,
    PRIMARY KEY (org_id, message_id, position),
    FOREIGN KEY (org_id, message_id) REFERENCES messages (org_id, id) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS message_recipients_org_email_idx ON message_recipients (org_id, email);

CREATE TABLE IF NOT EXISTS message_events (
    id                uuid PRIMARY KEY,
    org_id            uuid NOT NULL,
    message_id        uuid NOT NULL,
    event_type        text NOT NULL CHECK (event_type IN (
                          'queued', 'sent', 'delivered', 'deferred', 'bounced', 'complained',
                          'unsubscribed', 'opened', 'clicked', 'rejected', 'suppressed')),
    recipient         citext NOT NULL DEFAULT '',
    smtp_code         bigint,
    detail            text NOT NULL DEFAULT '',
    occurred_at       timestamptz NOT NULL,
    FOREIGN KEY (org_id, message_id) REFERENCES messages (org_id, id) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS message_events_org_message_idx ON message_events (org_id, message_id, occurred_at, id);

CREATE TABLE IF NOT EXISTS idempotency_keys (
    org_id            uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    operation         text NOT NULL CHECK (operation <> ''),
    idem_key          text NOT NULL CHECK (idem_key <> ''),
    request_hash      bytea NOT NULL CHECK (pg_catalog.octet_length(request_hash) = 32),
    state             text NOT NULL CHECK (state IN ('in_progress', 'completed')),
    resource_id       text,
    response          bytea,
    created_at        timestamptz NOT NULL,
    expires_at        timestamptz NOT NULL,
    PRIMARY KEY (org_id, operation, idem_key)
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS idempotency_keys_org_expires_idx ON idempotency_keys (org_id, expires_at);

-- No foreign key: audit rows outlive the organization (PLAN.md §3).
CREATE TABLE IF NOT EXISTS audit_logs (
    id                uuid PRIMARY KEY,
    org_id            uuid NOT NULL,
    actor_type        text NOT NULL CHECK (actor_type IN ('credential', 'mcp_token', 'user', 'system')),
    actor_id          text NOT NULL,
    action            text NOT NULL,
    tool_name         text NOT NULL DEFAULT '',
    args_sha256       text NOT NULL DEFAULT '',
    result_reason     text NOT NULL DEFAULT '',
    duration_ns       bigint NOT NULL DEFAULT 0,
    request_id        text NOT NULL DEFAULT '',
    occurred_at       timestamptz NOT NULL
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS audit_logs_org_occurred_idx ON audit_logs (org_id, occurred_at DESC, id DESC);

-- Transactional outbox (ports.OutboxStore): nats_msg_id is the message ID
-- (queue de-duplication), nats_subject is derived from the stream.
CREATE TABLE IF NOT EXISTS outbox_messages (
    message_id        uuid PRIMARY KEY,
    org_id            uuid NOT NULL,
    stream            text NOT NULL CHECK (stream IN ('transactional', 'marketing')),
    nats_subject      text NOT NULL,
    nats_msg_id       text NOT NULL,
    attempts          bigint NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    lease_until       timestamptz,
    created_at        timestamptz NOT NULL,
    CONSTRAINT outbox_messages_nats_msg_id_key UNIQUE (nats_msg_id),
    FOREIGN KEY (org_id, message_id) REFERENCES messages (org_id, id) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS outbox_messages_org_message_idx ON outbox_messages (org_id, message_id);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS outbox_messages_claim_idx ON outbox_messages (created_at, message_id);

-- Raw message content (ports.BlobStore, CONCORD_BLOB_DRIVER=postgres). No
-- foreign key: blobs are keyed by tenant only and removed by retention jobs.
CREATE TABLE IF NOT EXISTS message_blobs (
    org_id            uuid NOT NULL,
    blob_key          text NOT NULL CHECK (pg_catalog.octet_length(blob_key) BETWEEN 1 AND 256),
    content           bytea NOT NULL,
    size_bytes        bigint NOT NULL CHECK (size_bytes >= 0),
    created_at        timestamptz NOT NULL,
    PRIMARY KEY (org_id, blob_key)
);

-- Row-level security on every tenant table (the indexes above are on tables
-- created in this transaction, so they block nothing).
-- +goose StatementBegin
DO $rls$
DECLARE
    t text;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'credentials', 'domains', 'dns_checks', 'dkim_keys', 'messages', 'message_recipients',
        'message_events', 'idempotency_keys', 'audit_logs', 'outbox_messages', 'message_blobs',
        'organizations', 'suppression_list'
    ] LOOP
        EXECUTE pg_catalog.format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE pg_catalog.format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
    END LOOP;
    FOREACH t IN ARRAY ARRAY[
        'credentials', 'domains', 'dns_checks', 'dkim_keys', 'messages', 'message_recipients',
        'message_events', 'idempotency_keys', 'audit_logs', 'outbox_messages', 'message_blobs'
    ] LOOP
        EXECUTE pg_catalog.format(
            'CREATE POLICY tenant_isolation ON %I USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id())',
            t);
    END LOOP;
END
$rls$;
-- +goose StatementEnd

-- organizations: a transaction sees only the organization it is bound to.
CREATE POLICY org_self ON organizations
    USING (id = current_app_org_id()) WITH CHECK (id = current_app_org_id());

-- suppression_list: tenant rows under the tenant; platform rows (org_id NULL)
-- are readable by every tenant and writable only by concord_platform.
CREATE POLICY supp_read ON suppression_list FOR SELECT
    USING (org_id IS NULL OR org_id = current_app_org_id());
CREATE POLICY supp_tenant_insert ON suppression_list FOR INSERT
    WITH CHECK (org_id = current_app_org_id());
CREATE POLICY supp_tenant_update ON suppression_list FOR UPDATE
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY supp_tenant_delete ON suppression_list FOR DELETE
    USING (org_id = current_app_org_id());

-- Narrow cross-tenant access for the SECURITY DEFINER functions below.
CREATE POLICY platform_key_lookup ON credentials FOR SELECT TO concord_platform USING (true);
CREATE POLICY platform_claim_read ON outbox_messages FOR SELECT TO concord_platform USING (true);
CREATE POLICY platform_claim_update ON outbox_messages FOR UPDATE TO concord_platform
    USING (true) WITH CHECK (true);
CREATE POLICY platform_global_insert ON suppression_list FOR INSERT TO concord_platform
    WITH CHECK (org_id IS NULL);
CREATE POLICY platform_global_delete ON suppression_list FOR DELETE TO concord_platform
    USING (org_id IS NULL);

-- Authentication lookup: the tenant is unknown before the key is found. Inside
-- a tenant transaction it only sees that tenant's credentials.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_credential_by_key_id(p_key_id text)
RETURNS SETOF credentials
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT c.*
    FROM public.credentials AS c
    WHERE c.key_id = p_key_id
      AND (public.current_app_org_id() IS NULL OR c.org_id = public.current_app_org_id())
$fn$;
-- +goose StatementEnd

-- Outbox relay claim across tenants (one tenant inside a tenant transaction).
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_claim_outbox(p_now timestamptz, p_lease_until timestamptz, p_limit bigint)
RETURNS SETOF outbox_messages
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH due AS (
        SELECT o.message_id
        FROM public.outbox_messages AS o
        WHERE (o.lease_until IS NULL OR o.lease_until <= p_now)
          AND (public.current_app_org_id() IS NULL OR o.org_id = public.current_app_org_id())
        ORDER BY o.created_at, o.message_id
        LIMIT p_limit
        FOR UPDATE SKIP LOCKED
    )
    UPDATE public.outbox_messages AS o
    SET attempts = o.attempts + 1, lease_until = p_lease_until
    FROM due
    WHERE o.message_id = due.message_id
    RETURNING o.*
$fn$;
-- +goose StatementEnd

-- Platform-wide suppressions: refused inside a tenant transaction.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_add_global_suppression(
    p_id uuid, p_email text, p_reason text, p_detail text, p_created_at timestamptz)
RETURNS bigint
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH ins AS (
        INSERT INTO public.suppression_list (id, org_id, domain_id, email, reason, stream, source_detail, created_at)
        SELECT p_id, NULL, NULL, p_email, p_reason, 'all', p_detail, p_created_at
        WHERE public.current_app_org_id() IS NULL
        RETURNING 1
    )
    SELECT count(*) FROM ins
$fn$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_remove_global_suppression(p_email text)
RETURNS bigint
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH del AS (
        DELETE FROM public.suppression_list AS s
        WHERE s.org_id IS NULL AND s.domain_id IS NULL AND s.stream = 'all'
          AND s.email = p_email::public.citext
          AND public.current_app_org_id() IS NULL
        RETURNING 1
    )
    SELECT count(*) FROM del
$fn$;
-- +goose StatementEnd

-- Only concord_app may call them; set before the ownership transfer, which
-- carries the ACL over.
REVOKE ALL ON FUNCTION concord_credential_by_key_id(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_claim_outbox(timestamptz, timestamptz, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_add_global_suppression(uuid, text, text, text, timestamptz) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_remove_global_suppression(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_credential_by_key_id(text) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_claim_outbox(timestamptz, timestamptz, bigint) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_add_global_suppression(uuid, text, text, text, timestamptz) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_remove_global_suppression(text) TO concord_app;

-- Function ownership: ALTER ... OWNER requires the new owner to have CREATE
-- on the schema; it is granted only for the transfer.
GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_credential_by_key_id(text) OWNER TO concord_platform;
ALTER FUNCTION concord_claim_outbox(timestamptz, timestamptz, bigint) OWNER TO concord_platform;
ALTER FUNCTION concord_add_global_suppression(uuid, text, text, text, timestamptz) OWNER TO concord_platform;
ALTER FUNCTION concord_remove_global_suppression(text) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- Privileges: DML only for concord_app; audit_logs is append-only.
GRANT USAGE ON SCHEMA public TO concord_app;
GRANT SELECT, INSERT, UPDATE ON organizations TO concord_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON
    credentials, domains, dns_checks, dkim_keys, suppression_list, messages, message_recipients,
    message_events, idempotency_keys, outbox_messages, message_blobs
    TO concord_app;
GRANT SELECT, INSERT ON audit_logs TO concord_app;
GRANT SELECT ON credentials TO concord_platform;
GRANT SELECT, UPDATE ON outbox_messages TO concord_platform;
GRANT SELECT, INSERT, DELETE ON suppression_list TO concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_remove_global_suppression(text);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_add_global_suppression(uuid, text, text, text, timestamptz);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_claim_outbox(timestamptz, timestamptz, bigint);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_credential_by_key_id(text);

-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS message_blobs;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS outbox_messages;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS audit_logs;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS idempotency_keys;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS message_events;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS message_recipients;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS messages;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS suppression_list;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS dkim_keys;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS dns_checks;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS domains;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS credentials;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS organizations;

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS current_app_org_id();
REVOKE ALL ON SCHEMA public FROM concord_app;
REVOKE ALL ON SCHEMA public FROM concord_platform;
-- The roles and the extensions are cluster- or database-wide and may be used
-- by other databases; they are left in place.
