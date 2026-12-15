-- Contacts, audiences and contact imports (PLAN.md §3 block 14, docs/API.md
-- "Contacts and audiences", ports.ContactStore). Expand only: four new
-- tenant tables with their indexes, row-level security and grants, and one
-- SECURITY DEFINER claim function for the import runner. Nothing existing
-- changes.
--
-- contacts are personal data (docs/COMPLIANCE.md): an address, free-form
-- attributes, and the consent provenance (source, time, IP) the marketing
-- stream requires. The status column is the marketing state of the address;
-- it never overrides the suppression list, which every send still checks.
-- attributes is capped at 16 KB by the Mail Core; the database keeps a
-- looser backstop (jsonb text carries extra spaces).
--
-- audiences are static (explicit members in audience_members) or segments
-- (a validated filter AST in filter_json, evaluated by the store with
-- parameters only). audience_members reference both sides with the tenant
-- in the key, because a foreign-key check bypasses row-level security: a
-- member of tenant A can never point at a contact or audience of tenant B.
--
-- contact_import_jobs track the asynchronous CSV imports: the uploaded file
-- waits in the blob store under blob_key until the job has run, and the row
-- keeps only counts, a failure classification and a capped list of row
-- errors (row number, column name and a fixed code; never a cell value or an
-- address). lease_until is the claim lease of the import runner; a queued job
-- is due at its creation time.
--
-- The tables are new and empty, so their indexes are created with them, in
-- this transaction.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS contacts (
    id               uuid PRIMARY KEY,
    org_id           uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    email            citext NOT NULL CHECK (pg_catalog.octet_length(email::text) BETWEEN 3 AND 320),
    attributes       jsonb NOT NULL DEFAULT '{}'
                     CHECK (pg_catalog.jsonb_typeof(attributes) = 'object'
                            AND pg_catalog.octet_length(attributes::text) <= 32768),
    timezone         text CHECK (timezone IS NULL OR pg_catalog.octet_length(timezone) BETWEEN 1 AND 64),
    status           text NOT NULL DEFAULT 'pending'
                     CHECK (status IN ('pending', 'subscribed', 'unsubscribed', 'bounced', 'complained')),
    consent_source   text NOT NULL CHECK (pg_catalog.octet_length(consent_source) BETWEEN 1 AND 64),
    consent_at       timestamptz NOT NULL,
    consent_ip       inet,
    double_opt_in_at timestamptz,
    created_at       timestamptz NOT NULL,
    updated_at       timestamptz NOT NULL,
    CONSTRAINT contacts_org_email_key UNIQUE (org_id, email),
    -- Target of the composite foreign key that pins audience members to the
    -- contact's tenant.
    CONSTRAINT contacts_org_id_id_key UNIQUE (org_id, id)
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS contacts_org_created_idx ON contacts (org_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS audiences (
    id          uuid PRIMARY KEY,
    org_id      uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    name        text NOT NULL CHECK (pg_catalog.octet_length(name) BETWEEN 1 AND 255),
    kind        text NOT NULL DEFAULT 'static' CHECK (kind IN ('static', 'segment')),
    filter_json jsonb,
    created_at  timestamptz NOT NULL,
    updated_at  timestamptz NOT NULL,
    CONSTRAINT audiences_org_name_key UNIQUE (org_id, name),
    CONSTRAINT audiences_org_id_id_key UNIQUE (org_id, id),
    -- Only a segment has a filter, and a segment always has one.
    CONSTRAINT audiences_filter_matches_kind CHECK (
        (kind = 'segment') = (filter_json IS NOT NULL)
        AND (filter_json IS NULL OR (pg_catalog.jsonb_typeof(filter_json) = 'object'
                                     AND pg_catalog.octet_length(filter_json::text) <= 16384)))
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS audiences_org_created_idx ON audiences (org_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS audience_members (
    org_id      uuid NOT NULL,
    audience_id uuid NOT NULL,
    contact_id  uuid NOT NULL,
    created_at  timestamptz NOT NULL,
    PRIMARY KEY (audience_id, contact_id),
    FOREIGN KEY (org_id, audience_id) REFERENCES audiences (org_id, id) ON DELETE CASCADE,
    FOREIGN KEY (org_id, contact_id) REFERENCES contacts (org_id, id) ON DELETE CASCADE
);
-- The contact side: deleting a contact and listing its audiences.
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS audience_members_contact_idx ON audience_members (org_id, contact_id);

CREATE TABLE IF NOT EXISTS contact_import_jobs (
    id              uuid PRIMARY KEY,
    org_id          uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    status          text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'succeeded', 'failed')),
    provenance      text NOT NULL CHECK (provenance IN ('known', 'unknown')),
    blob_key        text NOT NULL CHECK (pg_catalog.octet_length(blob_key) BETWEEN 1 AND 255),
    size_bytes      bigint NOT NULL CHECK (size_bytes >= 0),
    attempts        bigint NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    lease_until     timestamptz NOT NULL,
    total_rows      bigint NOT NULL DEFAULT 0 CHECK (total_rows >= 0),
    created_count   bigint NOT NULL DEFAULT 0 CHECK (created_count >= 0),
    updated_count   bigint NOT NULL DEFAULT 0 CHECK (updated_count >= 0),
    duplicate_count bigint NOT NULL DEFAULT 0 CHECK (duplicate_count >= 0),
    invalid_count   bigint NOT NULL DEFAULT 0 CHECK (invalid_count >= 0),
    suppressed_count bigint NOT NULL DEFAULT 0 CHECK (suppressed_count >= 0),
    errors_json     jsonb NOT NULL DEFAULT '[]' CHECK (pg_catalog.jsonb_typeof(errors_json) = 'array'),
    failure_code    text CHECK (failure_code IS NULL OR pg_catalog.octet_length(failure_code) BETWEEN 1 AND 64),
    created_at      timestamptz NOT NULL,
    started_at      timestamptz,
    finished_at     timestamptz
);
-- The runner's claim: only jobs that still need a run.
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS contact_import_jobs_due_idx
    ON contact_import_jobs (lease_until, id) WHERE status IN ('queued', 'running');
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS contact_import_jobs_org_created_idx
    ON contact_import_jobs (org_id, created_at DESC, id DESC);

-- Row-level security exactly like 00001 (the tables are created in this
-- transaction, so nothing is blocked). goose runs the whole Up section in
-- one transaction, which squawk cannot see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE contacts ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE contacts FORCE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE audiences ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE audiences FORCE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE audience_members ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE audience_members FORCE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE contact_import_jobs ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE contact_import_jobs FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON contacts
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY tenant_isolation ON audiences
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY tenant_isolation ON audience_members
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY tenant_isolation ON contact_import_jobs
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- Narrow cross-tenant access for the claim function below.
CREATE POLICY platform_claim_read ON contact_import_jobs FOR SELECT TO concord_platform USING (true);
CREATE POLICY platform_claim_update ON contact_import_jobs FOR UPDATE TO concord_platform
    USING (true) WITH CHECK (true);

-- The import runner's claim across tenants (one tenant inside a tenant
-- transaction): jobs that are queued or whose lease has ended, oldest lease
-- first, skipping rows another replica holds. The claim counts the attempt
-- and moves lease_until to the new lease.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_claim_contact_imports(p_now timestamptz, p_lease_until timestamptz, p_limit bigint)
RETURNS SETOF contact_import_jobs
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH due AS (
        SELECT j.id
        FROM public.contact_import_jobs AS j
        WHERE j.status IN ('queued', 'running')
          AND j.lease_until <= p_now
          AND (public.current_app_org_id() IS NULL OR j.org_id = public.current_app_org_id())
        ORDER BY j.lease_until, j.id
        LIMIT p_limit
        FOR UPDATE SKIP LOCKED
    )
    UPDATE public.contact_import_jobs AS j
    SET attempts = j.attempts + 1, status = 'running',
        started_at = COALESCE(j.started_at, p_now), lease_until = p_lease_until
    FROM due
    WHERE j.id = due.id
    RETURNING j.*
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_claim_contact_imports(timestamptz, timestamptz, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_claim_contact_imports(timestamptz, timestamptz, bigint) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_claim_contact_imports(timestamptz, timestamptz, bigint) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- Privileges: DML only for concord_app, like the 00001 tenant tables.
REVOKE ALL ON contacts, audiences, audience_members, contact_import_jobs FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON contacts, audiences, audience_members, contact_import_jobs TO concord_app;
GRANT SELECT, UPDATE ON contact_import_jobs TO concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_claim_contact_imports(timestamptz, timestamptz, bigint);
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS contact_import_jobs;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS audience_members;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS audiences;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS contacts;
