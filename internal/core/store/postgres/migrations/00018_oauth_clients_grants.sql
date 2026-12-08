-- OAuth 2.1 authorization server for MCP clients, part 1 (PLAN.md §3 block
-- 15, docs/MCP_AND_TOOLS.md §6, ports.OAuthStore): dynamically registered
-- clients (RFC 7591) and grants (one user's consent for one client in one
-- organization, and the token family issued under it).
--
-- oauth_clients is a platform table (no org_id): a client is registered
-- before anyone signs in. oauth_grants is a tenant table with the usual
-- tenant_isolation policy (ENABLE and FORCE ROW LEVEL SECURITY) plus an
-- identity_plane policy for concord_identity, the only role that reaches
-- either table: codes and tokens are looked up by hash before their
-- organization is known (like org_members in 00006). concord_app gets
-- nothing; the development database's default privileges would grant it
-- every new table, so they are revoked explicitly.
--
-- PLAN.md's oauth_grants keeps the refresh token hash on the grant; tokens
-- live in their own table (00019) so rotation and reuse detection work per
-- token. The per-grant hourly_send_budget is not stored: the MCP send
-- budget (CONCORD_MCP_HOURLY_BUDGET) applies to every grant alike.
--
-- Expand only: new tables, their indexes (on tables created in this
-- transaction, so they block nothing), policies and grants.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS oauth_clients (
    id                  uuid PRIMARY KEY,
    client_name         text NOT NULL CHECK (pg_catalog.char_length(client_name) BETWEEN 1 AND 100),
    redirect_uris       text[] NOT NULL CHECK (pg_catalog.cardinality(redirect_uris) BETWEEN 1 AND 10),
    created_at          timestamptz NOT NULL,
    -- Last code exchange or refresh; NULL until the client obtains a token.
    -- Never-used clients are purged a day after registration, idle ones
    -- after 90 days (CONCORD_OAUTH_*_CLIENT_TTL).
    last_used_at        timestamptz
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS oauth_clients_unused_idx ON oauth_clients (created_at) WHERE last_used_at IS NULL;
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS oauth_clients_last_used_idx ON oauth_clients (last_used_at) WHERE last_used_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS oauth_grants (
    id                  uuid PRIMARY KEY,
    org_id              uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    user_id             uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    client_id           uuid NOT NULL REFERENCES oauth_clients (id) ON DELETE CASCADE,
    scopes              text[] NOT NULL CHECK (pg_catalog.cardinality(scopes) BETWEEN 1 AND 32),
    -- RFC 8707 audience of every token of the grant.
    resource            text NOT NULL CHECK (pg_catalog.octet_length(resource) BETWEEN 1 AND 2048),
    created_at          timestamptz NOT NULL,
    expires_at          timestamptz NOT NULL,
    last_used_at        timestamptz,
    revoked_at          timestamptz,
    revoke_reason       text CHECK (revoke_reason IN ('user', 'client', 'refresh_reuse', 'code_reuse', 'exchange_failed')),
    CONSTRAINT oauth_grants_revoked_has_reason CHECK ((revoked_at IS NULL) = (revoke_reason IS NULL))
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS oauth_grants_org_created_idx ON oauth_grants (org_id, created_at DESC, id DESC);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS oauth_grants_user_created_idx ON oauth_grants (user_id, created_at DESC, id DESC);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS oauth_grants_client_idx ON oauth_grants (client_id);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS oauth_grants_expires_idx ON oauth_grants (expires_at);

-- goose runs the whole Up section in one transaction, which squawk cannot
-- see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE oauth_grants ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE oauth_grants FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON oauth_grants
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY identity_plane ON oauth_grants TO concord_identity USING (true) WITH CHECK (true);

REVOKE ALL ON oauth_clients, oauth_grants FROM concord_app;
REVOKE ALL ON oauth_clients, oauth_grants FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON oauth_clients, oauth_grants TO concord_identity;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS oauth_grants;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS oauth_clients;
