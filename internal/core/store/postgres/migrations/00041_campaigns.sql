-- Campaigns (PLAN.md Phase 6, schema block 8 and the audience_id column of
-- block 14, ports.CampaignStore): a marketing send of one template to an
-- audience, started at once or at a time, fanned out in resumable batches.
--
-- A campaign owns no timing of its own: scheduling one creates a one-off row
-- in schedules (00038) whose payload names the campaign, so the fenced claim
-- of concord-scheduler (lease_epoch) is the only fencing there is.
--
-- campaigns keeps the template by slug, not by row: the send path renders the
-- published version of that moment, exactly like a scheduled template send.
-- audience_id is cleared when its audience is deleted (a campaign that still
-- has to send then fails with a stable reason instead of blocking the
-- audience delete). cursor is the opaque page cursor of the audience listing
-- the fan-out resumed from; it moves in the same transaction as the
-- recipient rows of its batch.
--
-- campaign_recipients is the progress of the fan-out: one row per contact
-- that has an outcome, keyed by (campaign, contact), so recording a contact
-- twice changes nothing and the counters of campaigns only ever count rows
-- that were really inserted. It holds a contact id and a fixed reason code,
-- never an address. contact_id has no foreign key on purpose: erasing a
-- contact leaves the pseudonymous row, so the history and counts of a sent
-- campaign stay true.
--
-- Expand only: two new tenant tables with their indexes, row-level security
-- and grants. Nothing existing changes; the tables are new and empty, so
-- their indexes are created with them.

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS campaigns (
    id               uuid PRIMARY KEY,
    org_id           uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    domain_id        uuid NOT NULL,
    audience_id      uuid,
    schedule_id      uuid REFERENCES schedules (id) ON DELETE SET NULL,
    name             text NOT NULL CHECK (pg_catalog.octet_length(name) BETWEEN 1 AND 255),
    template_slug    text NOT NULL CHECK (pg_catalog.octet_length(template_slug) BETWEEN 1 AND 128),
    from_address     citext NOT NULL CHECK (pg_catalog.octet_length(from_address::text) BETWEEN 3 AND 320),
    variables        jsonb NOT NULL DEFAULT '{}'
                     CHECK (pg_catalog.jsonb_typeof(variables) = 'object' AND pg_catalog.octet_length(variables::text) <= 32768),
    status           text NOT NULL DEFAULT 'draft'
                     CHECK (status IN ('draft', 'scheduled', 'fanning_out', 'paused', 'completed', 'canceled', 'failed')),
    cursor           text NOT NULL DEFAULT '' CHECK (pg_catalog.octet_length(cursor) <= 512),
    failure_reason   text CHECK (failure_reason IS NULL OR pg_catalog.octet_length(failure_reason) BETWEEN 1 AND 64),
    total_count      bigint NOT NULL DEFAULT 0 CHECK (total_count >= 0),
    sent_count       bigint NOT NULL DEFAULT 0 CHECK (sent_count >= 0),
    suppressed_count bigint NOT NULL DEFAULT 0 CHECK (suppressed_count >= 0),
    skipped_count    bigint NOT NULL DEFAULT 0 CHECK (skipped_count >= 0),
    scheduled_at     timestamptz,
    started_at       timestamptz,
    completed_at     timestamptz,
    created_at       timestamptz NOT NULL,
    updated_at       timestamptz NOT NULL,
    CONSTRAINT campaigns_org_id_id_key UNIQUE (org_id, id),
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE,
    FOREIGN KEY (org_id, audience_id) REFERENCES audiences (org_id, id) ON DELETE SET NULL (audience_id)
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS campaigns_org_created_idx ON campaigns (org_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS campaign_recipients (
    org_id      uuid NOT NULL,
    campaign_id uuid NOT NULL,
    contact_id  uuid NOT NULL,
    outcome     text NOT NULL CHECK (outcome IN ('sent', 'suppressed', 'skipped')),
    reason      text CHECK (reason IS NULL OR pg_catalog.octet_length(reason) BETWEEN 1 AND 64),
    message_id  uuid,
    created_at  timestamptz NOT NULL,
    PRIMARY KEY (campaign_id, contact_id),
    FOREIGN KEY (org_id, campaign_id) REFERENCES campaigns (org_id, id) ON DELETE CASCADE
);

-- Row-level security exactly like 00001 (the tables are created in this
-- transaction, so nothing is blocked). goose runs the whole Up section in
-- one transaction, which squawk cannot see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE campaigns ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE campaigns FORCE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE campaign_recipients ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE campaign_recipients FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON campaigns
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
CREATE POLICY tenant_isolation ON campaign_recipients
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- Privileges: only what the store needs.
REVOKE ALL ON campaigns FROM PUBLIC;
REVOKE ALL ON campaign_recipients FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON campaigns TO concord_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON campaign_recipients TO concord_app;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS campaign_recipients;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS campaigns;
