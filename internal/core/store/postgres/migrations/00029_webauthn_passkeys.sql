-- Console passkeys (WebAuthn), PLAN.md Phase 1 "Console identity": the
-- registered public-key credentials of a user and the single-use challenges
-- of the registration and sign-in ceremonies.
--
-- Like the other console identity tables (migration 00005) these are
-- platform rows without org_id and without row-level security. They are
-- reached only by concord_identity, never by concord_app: the default
-- privileges of the development database grant concord_app every new table,
-- so this migration revokes them explicitly. Only the public key of a
-- credential is stored; the private key never leaves the user's
-- authenticator. A challenge is deleted when it is used (single use) and
-- expires on its own.
--
-- Expand only: new tables, their indexes (on tables created in this
-- transaction, so they block nothing) and grants. users.passkey_enabled
-- (migration 00005) is now maintained by the identity store.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS webauthn_credentials (
    id                  uuid PRIMARY KEY,
    user_id             uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    credential_id       bytea NOT NULL CHECK (pg_catalog.octet_length(credential_id) BETWEEN 1 AND 1023),
    public_key          bytea NOT NULL CHECK (pg_catalog.octet_length(public_key) BETWEEN 1 AND 4096),
    name                text NOT NULL CHECK (pg_catalog.octet_length(name) BETWEEN 1 AND 200),
    attestation_type    text NOT NULL DEFAULT '' CHECK (pg_catalog.octet_length(attestation_type) <= 32),
    aaguid              bytea NOT NULL DEFAULT '\x'::bytea CHECK (pg_catalog.octet_length(aaguid) IN (0, 16)),
    transports          text[] NOT NULL DEFAULT '{}',
    sign_count          bigint NOT NULL DEFAULT 0 CHECK (sign_count >= 0),
    backup_eligible     boolean NOT NULL,
    backup_state        boolean NOT NULL,
    created_at          timestamptz NOT NULL,
    last_used_at        timestamptz,
    clone_suspected_at  timestamptz,
    CONSTRAINT webauthn_credentials_credential_id_key UNIQUE (credential_id)
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS webauthn_credentials_user_created_idx ON webauthn_credentials (user_id, created_at, id);

-- user_id is NULL for a usernameless sign-in (the authenticator names the
-- user). session_data is the library's ceremony state (challenge, relying
-- party, user verification policy), never a secret of the user.
CREATE TABLE IF NOT EXISTS webauthn_challenges (
    token_hash          bytea PRIMARY KEY CHECK (pg_catalog.octet_length(token_hash) = 32),
    user_id             uuid REFERENCES users (id) ON DELETE CASCADE,
    purpose             text NOT NULL CHECK (purpose IN ('register', 'login', 'mfa')),
    session_data        bytea NOT NULL CHECK (pg_catalog.octet_length(session_data) BETWEEN 1 AND 8192),
    created_at          timestamptz NOT NULL,
    expires_at          timestamptz NOT NULL
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS webauthn_challenges_expires_idx ON webauthn_challenges (expires_at);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS webauthn_challenges_user_idx ON webauthn_challenges (user_id);

-- concord_app never reaches the passkey tables.
REVOKE ALL ON webauthn_credentials, webauthn_challenges FROM concord_app;
REVOKE ALL ON webauthn_credentials, webauthn_challenges FROM PUBLIC;

GRANT SELECT, INSERT, UPDATE, DELETE ON webauthn_credentials TO concord_identity;
GRANT SELECT, INSERT, DELETE ON webauthn_challenges TO concord_identity;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS webauthn_challenges;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS webauthn_credentials;
