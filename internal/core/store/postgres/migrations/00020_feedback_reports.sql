-- Deliverability feedback reports (docs/DELIVERABILITY.md §7,
-- ports.FeedbackStore): DMARC aggregate reports (RFC 7489) and SMTP TLS
-- reports (RFC 8460) that mailbox providers send to the rua addresses of a
-- domain's DNS plan, kept 13 months (docs/COMPLIANCE.md §3).
--
-- Expand only: three new tenant tables with their indexes, row-level
-- security and grants. Nothing existing changes. The tables are new and
-- empty, so their indexes are created with them, in this transaction.
--
-- feedback_reports holds one header per report; the (org, domain, kind,
-- reporter, report ID) key makes ingestion idempotent. The rows are
-- aggregated before they are stored: per source IP for DMARC, per policy
-- and result type for TLS, so a report costs at most
-- model.MaxReportRows rows however many records it had. Every row is dated
-- by the UTC day its report's period begins (day), the column summaries
-- group by and the retention purge (00021) deletes by.
--
-- Reporter text (reporter, the reporting organization's name) comes from
-- the internet and is untrusted; the core bounds and sanitizes it, and the
-- CHECKs below bound it again. concord_app may insert, read and delete
-- (no UPDATE: a stored report never changes).

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS feedback_reports (
    id          uuid PRIMARY KEY,
    org_id      uuid NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    domain_id   uuid NOT NULL,
    kind        text NOT NULL CHECK (kind IN ('dmarc', 'tlsrpt')),
    report_id   text NOT NULL CHECK (pg_catalog.octet_length(report_id) BETWEEN 1 AND 256
                                     AND report_id ~ '^[ -~]+$'),
    reporter    text NOT NULL CHECK (pg_catalog.char_length(reporter) BETWEEN 1 AND 256),
    begin_at    timestamptz NOT NULL,
    end_at      timestamptz NOT NULL,
    day         date NOT NULL,
    received_at timestamptz NOT NULL,
    CONSTRAINT feedback_reports_period_check
        CHECK (begin_at < end_at AND end_at - begin_at <= interval '31 days'),
    CONSTRAINT feedback_reports_day_check CHECK (day = (begin_at AT TIME ZONE 'UTC')::date),
    -- The idempotency key. It leads with org_id, so another tenant's report
    -- can never collide with (and so reveal) this one.
    CONSTRAINT feedback_reports_report_key UNIQUE (org_id, domain_id, kind, reporter, report_id),
    -- Target of the rows' tenant-pinning foreign keys.
    CONSTRAINT feedback_reports_org_id_id_key UNIQUE (org_id, id),
    -- Pins the report to its domain's tenant (foreign-key checks bypass
    -- row-level security).
    FOREIGN KEY (org_id, domain_id) REFERENCES domains (org_id, id) ON DELETE CASCADE
);
-- Summaries and statistics: one domain's reports of one kind by day.
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS feedback_reports_domain_day_idx
    ON feedback_reports (org_id, domain_id, kind, day);
-- The per-domain daily ingestion quota.
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS feedback_reports_domain_received_idx
    ON feedback_reports (org_id, domain_id, received_at);
-- The retention purge (00021) across tenants, oldest first.
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS feedback_reports_day_idx ON feedback_reports (day, id);

CREATE TABLE IF NOT EXISTS dmarc_report_rows (
    org_id                 uuid NOT NULL,
    report_id              uuid NOT NULL,
    domain_id              uuid NOT NULL,
    day                    date NOT NULL,
    source_ip              inet NOT NULL CHECK (pg_catalog.masklen(source_ip) = CASE
                               WHEN pg_catalog.family(source_ip) = 4 THEN 32 ELSE 128 END),
    messages               bigint NOT NULL CHECK (messages >= 1),
    dkim_pass              bigint NOT NULL CHECK (dkim_pass BETWEEN 0 AND messages),
    spf_pass               bigint NOT NULL CHECK (spf_pass BETWEEN 0 AND messages),
    dmarc_pass             bigint NOT NULL CHECK (dmarc_pass BETWEEN 0 AND messages),
    disposition_none       bigint NOT NULL CHECK (disposition_none >= 0),
    disposition_quarantine bigint NOT NULL CHECK (disposition_quarantine >= 0),
    disposition_reject     bigint NOT NULL CHECK (disposition_reject >= 0),
    CONSTRAINT dmarc_report_rows_dispositions_check
        CHECK (disposition_none + disposition_quarantine + disposition_reject = messages),
    PRIMARY KEY (org_id, report_id, source_ip),
    FOREIGN KEY (org_id, report_id) REFERENCES feedback_reports (org_id, id) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS dmarc_report_rows_domain_day_idx
    ON dmarc_report_rows (org_id, domain_id, day);

CREATE TABLE IF NOT EXISTS tls_report_rows (
    org_id      uuid NOT NULL,
    report_id   uuid NOT NULL,
    domain_id   uuid NOT NULL,
    day         date NOT NULL,
    policy_type text NOT NULL CHECK (policy_type IN ('sts', 'tlsa', 'no-policy-found')),
    result_type text NOT NULL CHECK (result_type ~ '^[ -~]{1,64}$'),
    sessions    bigint NOT NULL CHECK (sessions >= 0),
    PRIMARY KEY (org_id, report_id, policy_type, result_type),
    FOREIGN KEY (org_id, report_id) REFERENCES feedback_reports (org_id, id) ON DELETE CASCADE
);
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS tls_report_rows_domain_day_idx
    ON tls_report_rows (org_id, domain_id, day);

-- Row-level security exactly like 00001 (the tables are created in this
-- transaction, so this blocks nothing). goose runs the whole Up section in
-- one transaction, which squawk cannot see.
-- squawk-ignore prefer-robust-stmts
ALTER TABLE feedback_reports ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE feedback_reports FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON feedback_reports
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
-- squawk-ignore prefer-robust-stmts
ALTER TABLE dmarc_report_rows ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE dmarc_report_rows FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON dmarc_report_rows
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());
-- squawk-ignore prefer-robust-stmts
ALTER TABLE tls_report_rows ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE tls_report_rows FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON tls_report_rows
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

REVOKE ALL ON feedback_reports, dmarc_report_rows, tls_report_rows FROM PUBLIC;
GRANT SELECT, INSERT, DELETE ON feedback_reports, dmarc_report_rows, tls_report_rows TO concord_app;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS tls_report_rows;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS dmarc_report_rows;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS feedback_reports;
