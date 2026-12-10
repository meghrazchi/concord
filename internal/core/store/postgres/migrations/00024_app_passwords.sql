-- Mailbox app passwords (docs/INBOX.md, PLAN.md Phase 4, ports.InboxStore):
-- per-device credentials of IMAP, POP3 and SMTP clients. The Mail Core owns
-- them (ADR-013); concord-inbox copies the hashes of the active ones to
-- Stalwart through InboxSyncService, and concord-smtp authenticates a
-- mailbox address with one through the core.
--
-- Expand only: one new tenant table with its indexes, row-level security
-- and grants. Nothing existing changes. The table is new and empty, so its
-- indexes are created with it, in this transaction.
--
-- secret_hash is the Argon2id PHC string of the whole secret; the secret
-- itself is never stored. key_id is the first 8 characters of the secret:
-- it finds the row at authentication so one hash is verified, not every
-- hash of the mailbox. mailbox_id references mailboxes (id), the primary
-- key of that table; a foreign-key check bypasses row-level security, so
-- the store pins the mailbox to the tenant in the same statement that
-- inserts. Deleting a mailbox deletes its app passwords.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS app_passwords (
    id           uuid PRIMARY KEY,
    org_id       uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    mailbox_id   uuid NOT NULL REFERENCES mailboxes (id) ON DELETE CASCADE,
    label        text NOT NULL CHECK (pg_catalog.char_length(label) BETWEEN 1 AND 64),
    key_id       text NOT NULL CHECK (key_id ~ '^[a-z2-7]{8}$'),
    secret_hash  text NOT NULL CHECK (secret_hash ~ '^\$argon2id\$' AND pg_catalog.length(secret_hash) <= 256),
    created_at   timestamptz NOT NULL,
    last_used_at timestamptz,
    revoked_at   timestamptz,
    CONSTRAINT app_passwords_key_id_key UNIQUE (mailbox_id, key_id)
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS app_passwords_mailbox_created_idx
    ON app_passwords (org_id, mailbox_id, created_at DESC, id DESC);

-- Row-level security exactly like 00001 (the table is created in this
-- transaction, so this blocks nothing). goose runs the whole Up section in
-- one transaction, which squawk cannot see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE app_passwords ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE app_passwords FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON app_passwords
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- Privileges: only what the store needs. Rows are never deleted by the
-- store (revoking sets revoked_at; the mailbox delete cascades) and no
-- platform role reads them.
REVOKE ALL ON app_passwords FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE ON app_passwords TO concord_app;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS app_passwords;
