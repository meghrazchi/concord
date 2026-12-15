-- Versioned message templates (PLAN.md §3 block 7, docs/API.md §7,
-- ports.TemplateStore). Expand-only: two new tables, their indexes,
-- policies and grants. Nothing existing changes.
--
-- templates is one row per (organization, slug); template_versions holds
-- the immutable revisions of one template. A version keeps the compiled
-- HTML with its Liquid markup left in (mjml_source is the author's MJML,
-- NULL for a template written as HTML), the Liquid subject and plain-text
-- part, and the variables a send must supply. templates.active_version_id
-- is the published version a send by slug renders; it has no foreign key
-- because the two tables reference each other, and the store only ever
-- sets it from a version of the same template.
--
-- Both tables carry org_id under the same tenant_isolation policy as
-- 00001. The composite foreign keys pin a version to its template's
-- tenant (foreign-key checks bypass row-level security).

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS templates (
    id                  uuid PRIMARY KEY,
    org_id              uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    slug                citext NOT NULL CHECK (pg_catalog.length(slug::text) BETWEEN 1 AND 64),
    name                text NOT NULL CHECK (pg_catalog.octet_length(name) BETWEEN 1 AND 200),
    stream              text NOT NULL CHECK (stream IN ('transactional', 'marketing')),
    active_version_id   uuid,
    created_at          timestamptz NOT NULL,
    CONSTRAINT templates_org_slug_key UNIQUE (org_id, slug),
    CONSTRAINT templates_org_id_id_key UNIQUE (org_id, id)
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS templates_org_created_idx ON templates (org_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS template_versions (
    id                  uuid PRIMARY KEY,
    org_id              uuid NOT NULL,
    template_id         uuid NOT NULL,
    version_num         integer NOT NULL CHECK (version_num >= 1),
    subject_liquid      text NOT NULL CHECK (pg_catalog.octet_length(subject_liquid) <= 262144),
    mjml_source         text CHECK (pg_catalog.octet_length(mjml_source) <= 262144),
    compiled_html       text NOT NULL CHECK (pg_catalog.octet_length(compiled_html) BETWEEN 1 AND 1048576),
    plain_text          text NOT NULL CHECK (pg_catalog.octet_length(plain_text) <= 262144),
    required_vars       text[] NOT NULL DEFAULT '{}',
    created_at          timestamptz NOT NULL,
    CONSTRAINT template_versions_template_num_key UNIQUE (template_id, version_num),
    FOREIGN KEY (org_id, template_id) REFERENCES templates (org_id, id) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS template_versions_org_template_created_idx
    ON template_versions (org_id, template_id, created_at DESC, id DESC);

-- Row-level security exactly like 00001 (the indexes above are on tables
-- created in this transaction, so they block nothing). goose runs the whole
-- Up section in one transaction, which squawk cannot see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE templates ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE templates FORCE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE template_versions ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE template_versions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON templates
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY tenant_isolation ON template_versions
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- Privileges: DML only for concord_app, like the 00001 tenant tables.
GRANT SELECT, INSERT, UPDATE, DELETE ON templates, template_versions TO concord_app;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS template_versions;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS templates;
