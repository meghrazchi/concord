-- Console identity, platform part (PLAN.md §3 blocks 2 and 15, docs/API.md
-- §8, ports.IdentityStore): users, their recovery codes, server-side
-- sessions, single-use tokens (e-mail verification, password reset, second
-- login step) and the identity audit trail.
--
-- These are platform rows (no org_id). They are reached only by
-- concord_identity, a NOLOGIN role created here (deployments grant it to the
-- login the core's identity pool uses, CONCORD_IDENTITY_DATABASE_URL), never
-- by concord_app: the default privileges of the development database grant
-- concord_app every new table, so this migration revokes them explicitly.
-- Secrets are never stored: passwords as Argon2id PHC strings, the TOTP
-- secret envelope-encrypted, and every token, session and recovery code as
-- its SHA-256 only.
--
-- Expand only: new role, new tables, their indexes (on tables created in
-- this transaction, so they block nothing) and grants.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- +goose StatementBegin
DO $roles$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'concord_identity') THEN
        CREATE ROLE concord_identity NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION;
    END IF;
    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_roles
        WHERE rolname = 'concord_identity' AND (rolsuper OR rolbypassrls)
    ) THEN
        RAISE EXCEPTION 'concord_identity must not be SUPERUSER or BYPASSRLS';
    END IF;
END
$roles$;
-- +goose StatementEnd

CREATE TABLE IF NOT EXISTS users (
    id                  uuid PRIMARY KEY,
    email               citext NOT NULL CHECK (pg_catalog.length(email::text) BETWEEN 3 AND 254),
    password_hash       text CHECK (password_hash IS NULL OR pg_catalog.octet_length(password_hash) BETWEEN 1 AND 512),
    email_verified_at   timestamptz,
    totp_secret_enc     bytea CHECK (totp_secret_enc IS NULL OR pg_catalog.octet_length(totp_secret_enc) > 0),
    totp_enabled_at     timestamptz,
    totp_last_step      bigint NOT NULL DEFAULT 0 CHECK (totp_last_step >= 0),
    passkey_enabled     boolean NOT NULL DEFAULT false,
    password_changed_at timestamptz,
    created_at          timestamptz NOT NULL,
    CONSTRAINT users_email_key UNIQUE (email),
    CONSTRAINT users_totp_enabled_has_secret CHECK (totp_enabled_at IS NULL OR totp_secret_enc IS NOT NULL)
);

CREATE TABLE IF NOT EXISTS user_recovery_codes (
    user_id             uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    code_hash           bytea NOT NULL CHECK (pg_catalog.octet_length(code_hash) = 32),
    used_at             timestamptz,
    created_at          timestamptz NOT NULL,
    PRIMARY KEY (user_id, code_hash)
);

-- PLAN.md block 15 with three additions: last_seen_at, absolute_expires_at
-- (expires_at is the idle expiry) and a user_agent bound.
CREATE TABLE IF NOT EXISTS user_sessions (
    id                  uuid PRIMARY KEY,
    user_id             uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    token_hash          bytea NOT NULL CHECK (pg_catalog.octet_length(token_hash) = 32),
    mfa_at              timestamptz,
    ip_address          inet,
    user_agent          text NOT NULL DEFAULT '' CHECK (pg_catalog.octet_length(user_agent) <= 512),
    created_at          timestamptz NOT NULL,
    last_seen_at        timestamptz NOT NULL,
    expires_at          timestamptz NOT NULL,
    absolute_expires_at timestamptz NOT NULL,
    revoked_at          timestamptz,
    CONSTRAINT user_sessions_token_hash_key UNIQUE (token_hash)
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS user_sessions_user_created_idx ON user_sessions (user_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS user_tokens (
    token_hash          bytea PRIMARY KEY CHECK (pg_catalog.octet_length(token_hash) = 32),
    user_id             uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    purpose             text NOT NULL CHECK (purpose IN ('email_verify', 'password_reset', 'mfa_login')),
    created_at          timestamptz NOT NULL,
    expires_at          timestamptz NOT NULL,
    used_at             timestamptz
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS user_tokens_user_idx ON user_tokens (user_id, purpose) WHERE used_at IS NULL;

-- No foreign keys: the trail outlives users and organizations. It never
-- holds an address, password, token or code.
CREATE TABLE IF NOT EXISTS identity_events (
    id                  uuid PRIMARY KEY,
    user_id             uuid,
    org_id              uuid,
    action              text NOT NULL CHECK (pg_catalog.octet_length(action) BETWEEN 1 AND 64),
    result              text NOT NULL DEFAULT 'OK' CHECK (pg_catalog.octet_length(result) BETWEEN 1 AND 64),
    ip_address          inet,
    request_id          text NOT NULL DEFAULT '' CHECK (pg_catalog.octet_length(request_id) <= 128),
    occurred_at         timestamptz NOT NULL
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS identity_events_user_occurred_idx ON identity_events (user_id, occurred_at DESC, id DESC);

-- concord_app never reaches the platform identity tables.
REVOKE ALL ON users, user_recovery_codes, user_sessions, user_tokens, identity_events FROM concord_app;
REVOKE ALL ON users, user_recovery_codes, user_sessions, user_tokens, identity_events FROM PUBLIC;

GRANT USAGE ON SCHEMA public TO concord_identity;
GRANT SELECT, INSERT, UPDATE ON users TO concord_identity;
GRANT SELECT, INSERT, UPDATE, DELETE ON user_recovery_codes, user_sessions, user_tokens TO concord_identity;
-- Append-only trail.
GRANT SELECT, INSERT ON identity_events TO concord_identity;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS identity_events;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS user_tokens;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS user_sessions;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS user_recovery_codes;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS users;
REVOKE ALL ON SCHEMA public FROM concord_identity;
-- The role is cluster-wide and may be used by other databases; it is left
-- in place.
