-- Shared mailboxes (docs/INBOX.md, PLAN.md Phase 4, ports.InboxStore): a
-- grant lets one mailbox open another mailbox of the same organization and
-- domain, for reading or for reading and changing its mail. The Mail Core
-- owns the grants (ADR-013); concord-inbox applies them to Stalwart as
-- folder access lists, and the webmail JMAP proxy asks the core which
-- accounts a signed-in mailbox may open.
--
-- Expand only: one new tenant table with its index, row-level security and
-- grants. Nothing existing changes. The table is new and empty, so its index
-- is created with it, in this transaction.
--
-- Both mailboxes reference mailboxes (id), the primary key of that table; a
-- foreign-key check bypasses row-level security, so the store inserts only
-- when both mailboxes belong to the tenant and to the named domain, in the
-- statement that inserts. Deleting either mailbox deletes the grant.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS mailbox_shares (
    org_id             uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    domain_id          uuid NOT NULL,
    mailbox_id         uuid NOT NULL REFERENCES mailboxes (id) ON DELETE CASCADE,
    grantee_mailbox_id uuid NOT NULL REFERENCES mailboxes (id) ON DELETE CASCADE,
    rights             text NOT NULL CHECK (rights IN ('read', 'read_write')),
    created_at         timestamptz NOT NULL,
    PRIMARY KEY (mailbox_id, grantee_mailbox_id),
    CONSTRAINT mailbox_shares_not_self CHECK (mailbox_id <> grantee_mailbox_id),
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS mailbox_shares_grantee_idx
    ON mailbox_shares (org_id, grantee_mailbox_id, created_at, mailbox_id);

-- Row-level security exactly like 00001 (the table is created in this
-- transaction, so this blocks nothing). goose runs the whole Up section in
-- one transaction, which squawk cannot see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE mailbox_shares ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE mailbox_shares FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON mailbox_shares
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- Privileges: only what the store needs.
REVOKE ALL ON mailbox_shares FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON mailbox_shares TO concord_app;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS mailbox_shares;
