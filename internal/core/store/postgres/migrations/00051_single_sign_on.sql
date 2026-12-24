-- Single sign-on with OpenID Connect (PLAN.md Phase 6, ports.SSOStore): the
-- identity provider of an organization and the sign-ins that are on their
-- way through one.
--
-- Both are tenant tables (org_id, forced row-level security, ON DELETE
-- CASCADE). The console identity plane reaches them as concord_identity
-- (policy identity_plane), because a sign-in is looked up by e-mail domain
-- or state hash before the organization is known. The client secret is
-- envelope-encrypted by the KeyManager; of the state only the SHA-256 is
-- stored.
--
-- Expand only: two new tables, their indexes and grants.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS org_sso_configs (
    org_id              uuid PRIMARY KEY REFERENCES organizations (id) ON DELETE CASCADE,
    issuer              text NOT NULL CHECK (pg_catalog.octet_length(issuer) BETWEEN 1 AND 512),
    client_id           text NOT NULL CHECK (pg_catalog.octet_length(client_id) BETWEEN 1 AND 256),
    client_secret_enc   bytea NOT NULL CHECK (pg_catalog.octet_length(client_secret_enc) > 0),
    email_domain        text NOT NULL CHECK (pg_catalog.octet_length(email_domain) BETWEEN 3 AND 253),
    default_role        text NOT NULL CHECK (default_role IN ('admin', 'developer', 'marketer', 'mailbox_user')),
    enabled             boolean NOT NULL,
    trust_idp_mfa       boolean NOT NULL,
    updated_by          uuid NOT NULL,
    updated_at          timestamptz NOT NULL
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS org_sso_configs_email_domain_idx ON org_sso_configs (email_domain) WHERE enabled;

CREATE TABLE IF NOT EXISTS org_sso_logins (
    state_hash          bytea PRIMARY KEY CHECK (pg_catalog.octet_length(state_hash) = 32),
    org_id              uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    nonce               text NOT NULL CHECK (pg_catalog.octet_length(nonce) BETWEEN 1 AND 128),
    code_verifier       text NOT NULL CHECK (pg_catalog.octet_length(code_verifier) BETWEEN 43 AND 128),
    created_at          timestamptz NOT NULL,
    expires_at          timestamptz NOT NULL
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS org_sso_logins_expires_idx ON org_sso_logins (expires_at);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS org_sso_logins_org_idx ON org_sso_logins (org_id);

-- goose runs the whole Up section in one transaction, which squawk cannot
-- see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE org_sso_configs ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE org_sso_configs FORCE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE org_sso_logins ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE org_sso_logins FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON org_sso_configs
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY tenant_isolation ON org_sso_logins
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY identity_plane ON org_sso_configs TO concord_identity USING (true) WITH CHECK (true);
CREATE POLICY identity_plane ON org_sso_logins TO concord_identity USING (true) WITH CHECK (true);

REVOKE ALL ON org_sso_configs, org_sso_logins FROM concord_app;
REVOKE ALL ON org_sso_configs, org_sso_logins FROM PUBLIC;
GRANT SELECT ON org_sso_configs, org_sso_logins TO concord_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON org_sso_configs TO concord_identity;
GRANT SELECT, INSERT, DELETE ON org_sso_logins TO concord_identity;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS org_sso_logins;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS org_sso_configs;
