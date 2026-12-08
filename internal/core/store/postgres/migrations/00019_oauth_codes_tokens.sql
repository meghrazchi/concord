-- OAuth 2.1 authorization server for MCP clients, part 2 (ports.OAuthStore):
-- authorization codes and tokens. Both are tenant tables keyed by the
-- SHA-256 of the code or token (never the value itself), with the
-- tenant_isolation and identity_plane policies of 00018 and grants to
-- concord_identity only.
--
-- A code is single use and lives at most 60 seconds; it is bound to the
-- client, the redirect URI and the PKCE S256 challenge (user, organization
-- and scopes come from its grant). A refresh token is single use too:
-- rotation marks it used, and presenting a used one revokes its grant
-- (reuse detection). Both are enforced by conditional UPDATEs, so they hold
-- across replicas. Used and expired rows stay until the purge job removes
-- them a while later, which is what lets a replay be recognized.
--
-- Expand only: new tables, their indexes (created in this transaction, so
-- they block nothing), policies and grants.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS oauth_codes (
    code_hash           bytea PRIMARY KEY CHECK (pg_catalog.octet_length(code_hash) = 32),
    grant_id            uuid NOT NULL REFERENCES oauth_grants (id) ON DELETE CASCADE,
    org_id              uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    client_id           uuid NOT NULL,
    redirect_uri        text NOT NULL CHECK (pg_catalog.octet_length(redirect_uri) BETWEEN 1 AND 2048),
    -- BASE64URL(SHA-256(code_verifier)): always 43 characters.
    code_challenge      text NOT NULL CHECK (pg_catalog.octet_length(code_challenge) = 43),
    created_at          timestamptz NOT NULL,
    expires_at          timestamptz NOT NULL,
    used_at             timestamptz,
    CONSTRAINT oauth_codes_short_lived CHECK (expires_at <= created_at + interval '60 seconds')
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS oauth_codes_org_idx ON oauth_codes (org_id, created_at);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS oauth_codes_grant_idx ON oauth_codes (grant_id);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS oauth_codes_expires_idx ON oauth_codes (expires_at);

CREATE TABLE IF NOT EXISTS oauth_tokens (
    token_hash          bytea PRIMARY KEY CHECK (pg_catalog.octet_length(token_hash) = 32),
    kind                text NOT NULL CHECK (kind IN ('access', 'refresh')),
    grant_id            uuid NOT NULL REFERENCES oauth_grants (id) ON DELETE CASCADE,
    org_id              uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    scopes              text[] NOT NULL CHECK (pg_catalog.cardinality(scopes) BETWEEN 1 AND 32),
    created_at          timestamptz NOT NULL,
    expires_at          timestamptz NOT NULL,
    -- A rotated refresh token; any later use is reuse.
    used_at             timestamptz,
    -- An access token revoked on its own (RFC 7009).
    revoked_at          timestamptz
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS oauth_tokens_org_idx ON oauth_tokens (org_id, created_at);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS oauth_tokens_grant_idx ON oauth_tokens (grant_id);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS oauth_tokens_expires_idx ON oauth_tokens (expires_at);

-- squawk-ignore prefer-robust-stmts
ALTER TABLE oauth_codes ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE oauth_codes FORCE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE oauth_tokens ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE oauth_tokens FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON oauth_codes
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY tenant_isolation ON oauth_tokens
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY identity_plane ON oauth_codes TO concord_identity USING (true) WITH CHECK (true);
CREATE POLICY identity_plane ON oauth_tokens TO concord_identity USING (true) WITH CHECK (true);

REVOKE ALL ON oauth_codes, oauth_tokens FROM concord_app;
REVOKE ALL ON oauth_codes, oauth_tokens FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON oauth_codes, oauth_tokens TO concord_identity;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS oauth_tokens;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS oauth_codes;
