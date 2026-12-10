-- Mailbox retention, erasure and export (docs/COMPLIANCE.md, docs/INBOX.md
-- section 9, PLAN.md Phase 4). The Mail Core owns the state (ADR-013);
-- concord-inbox carries the requests out against Stalwart and the search
-- index.
--
-- Expand only: one column with a constant default and one new tenant table.
-- Nothing existing is rewritten, renamed or dropped, and no code that does
-- not know the column breaks.
--
-- mailboxes.retention_days is how many days mail is kept; 0 keeps it until
-- the user deletes it. A column with a constant default does not rewrite
-- the table (PostgreSQL 11+), and the check is added NOT VALID then
-- validated in the next statement, which takes only a share-update lock.
--
-- mailbox_data_requests holds one row per request to erase or export the
-- mail of a mailbox. At most one request of a kind is pending per mailbox,
-- so a repeated request returns the one already waiting. Deleting the
-- mailbox deletes its requests (the account is deleted with it).
-- download_url is a signed link (a bearer credential): it is cleared when
-- the export expires and is never logged.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

ALTER TABLE mailboxes ADD COLUMN IF NOT EXISTS retention_days bigint NOT NULL DEFAULT 0;
-- +goose StatementBegin
DO $con$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_catalog.pg_constraint
        WHERE conname = 'mailboxes_retention_days_range' AND conrelid = 'public.mailboxes'::regclass
    ) THEN
        ALTER TABLE mailboxes ADD CONSTRAINT mailboxes_retention_days_range
            CHECK (retention_days BETWEEN 0 AND 3650) NOT VALID;
    END IF;
END
$con$;
-- +goose StatementEnd
-- squawk-ignore prefer-robust-stmts
ALTER TABLE mailboxes VALIDATE CONSTRAINT mailboxes_retention_days_range;

CREATE TABLE IF NOT EXISTS mailbox_data_requests (
    id            uuid PRIMARY KEY,
    org_id        uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    domain_id     uuid NOT NULL,
    mailbox_id    uuid NOT NULL REFERENCES mailboxes (id) ON DELETE CASCADE,
    kind          text NOT NULL CHECK (kind IN ('erase', 'export')),
    status        text NOT NULL CHECK (status IN ('pending', 'completed', 'failed', 'expired')),
    requested_by  text NOT NULL CHECK (pg_catalog.char_length(requested_by) BETWEEN 1 AND 128),
    requested_at  timestamptz NOT NULL,
    completed_at  timestamptz,
    message_count bigint NOT NULL DEFAULT 0 CHECK (message_count >= 0),
    size_bytes    bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    download_url  text CHECK (pg_catalog.char_length(download_url) <= 4096),
    expires_at    timestamptz,
    failure_code  text CHECK (failure_code IN ('mailbox_missing', 'export_failed')),
    CONSTRAINT mailbox_data_requests_failure_matches_status CHECK ((status = 'failed') = (failure_code IS NOT NULL)),
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE UNIQUE INDEX IF NOT EXISTS mailbox_data_requests_pending_key
    ON mailbox_data_requests (mailbox_id, kind) WHERE status = 'pending';
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS mailbox_data_requests_domain_work_idx
    ON mailbox_data_requests (org_id, domain_id, requested_at, id) WHERE status IN ('pending', 'completed');
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS mailbox_data_requests_mailbox_idx
    ON mailbox_data_requests (org_id, mailbox_id, requested_at DESC, id DESC);

-- Row-level security exactly like 00001 (the table is created in this
-- transaction, so this blocks nothing).
-- squawk-ignore prefer-robust-stmts
ALTER TABLE mailbox_data_requests ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE mailbox_data_requests FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON mailbox_data_requests
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- Privileges: only what the store needs. Requests are never deleted by the
-- store (the mailbox delete cascades) and no platform role reads them.
REVOKE ALL ON mailbox_data_requests FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE ON mailbox_data_requests TO concord_app;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS mailbox_data_requests;
-- squawk-ignore ban-drop-column
ALTER TABLE mailboxes DROP COLUMN IF EXISTS retention_days;
