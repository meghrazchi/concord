-- The credit ledger (ADR-027 addendum 2026-12-16, credits and gift credits).
--
-- credit_ledger is per organization (tenant data, forced row-level security
-- like every tenant table) and append-only for every role:
--   * concord_app holds INSERT and SELECT and nothing else;
--   * a statement-level trigger rejects UPDATE, DELETE and TRUNCATE for every
--     role, the table owner (concord_migrator) included, and it is enabled
--     ALWAYS, so session_replication_role = replica does not skip it. A
--     mistake is fixed by a new 'reversal' row that names the original.
-- There is no foreign key to organizations: the rows are financial records
-- and outlive the organization like audit_logs, whose purge would otherwise
-- have to delete them. The balance is derived from the amounts; balance_after
-- is the running balance the Mail Core computes under a per-organization
-- advisory lock (pg_advisory_xact_lock), and the scheduled check compares
-- it with the sum. seq orders an organization's rows by insertion.
--
-- Cross-tenant reads, as SECURITY DEFINER functions owned by concord_platform
-- (ADR-003 addendum): the gifts whose expiry has passed (the periodic expiry
-- job) and the consistency check of the ledgers. The function owner reads
-- credit_ledger and audit_logs through two SELECT-only policies; it can
-- write neither.
--
-- Expand only: one new table with its indexes, one trigger function, two
-- functions, one policy and grant on an existing table (audit_logs).

-- +goose Up
SET lock_timeout = '5s';
SET statement_timeout = '60s';

CREATE TABLE IF NOT EXISTS credit_ledger (
    id              uuid PRIMARY KEY,
    org_id          uuid NOT NULL,
    seq             bigint NOT NULL GENERATED ALWAYS AS IDENTITY,
    kind            text NOT NULL CHECK (kind IN ('gift', 'purchase', 'usage', 'expiry', 'reversal')),
    amount          bigint NOT NULL CHECK (amount BETWEEN -1000000000000 AND 1000000000000),
    currency        text NOT NULL CHECK (currency ~ '^[a-z]{3}$'),
    balance_after   bigint NOT NULL,
    actor_type      text NOT NULL CHECK (actor_type IN ('staff', 'system', 'stripe')),
    actor           text NOT NULL CHECK (pg_catalog.octet_length(actor) BETWEEN 1 AND 64),
    reason          text NOT NULL DEFAULT '' CHECK (pg_catalog.char_length(reason) <= 200),
    ticket          text NOT NULL DEFAULT '' CHECK (pg_catalog.octet_length(ticket) <= 64),
    reverses        uuid,
    expires_at      timestamptz,
    idempotency_key text NOT NULL CHECK (pg_catalog.octet_length(idempotency_key) BETWEEN 1 AND 255),
    created_at      timestamptz NOT NULL,
    CONSTRAINT credit_ledger_org_id_key UNIQUE (org_id, id),
    CONSTRAINT credit_ledger_org_seq_key UNIQUE (org_id, seq),
    CONSTRAINT credit_ledger_idempotency_key UNIQUE (org_id, idempotency_key),
    -- One reversal per entry (NULLs are distinct, so other kinds do not count).
    CONSTRAINT credit_ledger_one_reversal_key UNIQUE (org_id, reverses),
    CONSTRAINT credit_ledger_reverses_fkey FOREIGN KEY (org_id, reverses) REFERENCES credit_ledger (org_id, id),
    CONSTRAINT credit_ledger_sign CHECK (
        (kind IN ('gift', 'purchase') AND amount > 0)
        OR (kind = 'usage' AND amount < 0)
        OR (kind = 'expiry' AND amount <= 0)
        OR (kind = 'reversal' AND amount <> 0)
    ),
    CONSTRAINT credit_ledger_reverses_kind CHECK ((kind = 'reversal') = (reverses IS NOT NULL)),
    CONSTRAINT credit_ledger_expires_kind CHECK (expires_at IS NULL OR kind = 'gift'),
    CONSTRAINT credit_ledger_staff_reason CHECK (
        actor_type <> 'staff' OR (kind NOT IN ('gift', 'reversal')) OR (reason <> '' AND ticket <> '')
    )
);

-- The expiry job finds the gifts that are due without scanning the ledger.
-- squawk-ignore require-concurrent-index-creation
CREATE INDEX IF NOT EXISTS credit_ledger_gift_expiry_idx ON credit_ledger (expires_at, org_id, id)
    WHERE kind = 'gift' AND expires_at IS NOT NULL;

-- squawk-ignore prefer-robust-stmts
ALTER TABLE credit_ledger ENABLE ROW LEVEL SECURITY;
-- squawk-ignore prefer-robust-stmts
ALTER TABLE credit_ledger FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON credit_ledger
    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- Append-only for every role, the owner included.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION credit_ledger_reject_change()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $fn$
BEGIN
    RAISE EXCEPTION 'credit_ledger is append-only: % is not allowed; add a reversal entry instead', TG_OP
        USING ERRCODE = 'restrict_violation';
END
$fn$;
-- +goose StatementEnd

CREATE TRIGGER credit_ledger_append_only
    BEFORE UPDATE OR DELETE OR TRUNCATE ON credit_ledger
    FOR EACH STATEMENT EXECUTE FUNCTION credit_ledger_reject_change();
-- squawk-ignore prefer-robust-stmts
ALTER TABLE credit_ledger ENABLE ALWAYS TRIGGER credit_ledger_append_only;

REVOKE ALL ON credit_ledger FROM PUBLIC;
GRANT SELECT, INSERT ON credit_ledger TO concord_app;

-- The function owner may read the ledger and the audit log, never write them.
CREATE POLICY platform_credit_ledger_read ON credit_ledger FOR SELECT TO concord_platform USING (true);
GRANT SELECT ON credit_ledger TO concord_platform;
CREATE POLICY platform_credit_audit_read ON audit_logs FOR SELECT TO concord_platform USING (true);
GRANT SELECT ON audit_logs TO concord_platform;

-- The gifts whose expiry has passed at p_now and that have no expiry entry,
-- as a JSON array of {org_id, id} ordered by (org_id, id) after
-- (p_after_org, p_after_id). Inside a tenant transaction only that
-- tenant's gifts are visible.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_list_expired_credit_gifts(p_now timestamptz, p_after_org uuid, p_after_id uuid, p_limit bigint)
RETURNS jsonb
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    SELECT COALESCE(jsonb_agg(page ORDER BY page.org_id, page.id), '[]'::jsonb)
    FROM (
        SELECT g.org_id, g.id
        FROM public.credit_ledger AS g
        WHERE g.kind = 'gift' AND g.expires_at IS NOT NULL AND g.expires_at <= p_now
          AND (g.org_id, g.id) > (p_after_org, p_after_id)
          AND (public.current_app_org_id() IS NULL OR g.org_id = public.current_app_org_id())
          AND NOT EXISTS (
              SELECT 1 FROM public.credit_ledger AS e
              WHERE e.org_id = g.org_id AND e.idempotency_key = 'expiry:' || g.id::text
          )
        ORDER BY g.org_id, g.id
        LIMIT p_limit
    ) AS page
$fn$;
-- +goose StatementEnd

-- The consistency check: how many organizations have a ledger, which ones
-- have a last balance_after that differs from the sum of their amounts (at
-- most p_limit), and how many gifts and reversals by staff have no row in
-- the organization's audit log (the audit row names the entry by its UUID in
-- request_id). It reads the whole ledger; revisit with a watermark when the
-- table passes ten million rows.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION concord_check_credit_ledgers(p_limit bigint)
RETURNS jsonb
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $fn$
    WITH totals AS (
        SELECT l.org_id, sum(l.amount)::bigint AS total,
               (array_agg(l.balance_after ORDER BY l.seq DESC))[1] AS last_balance
        FROM public.credit_ledger AS l
        WHERE public.current_app_org_id() IS NULL OR l.org_id = public.current_app_org_id()
        GROUP BY l.org_id
    ), mismatched AS (
        SELECT t.org_id FROM totals AS t WHERE t.total <> t.last_balance ORDER BY t.org_id LIMIT p_limit
    ), unaudited AS (
        SELECT count(*) AS n
        FROM public.credit_ledger AS l
        WHERE l.actor_type = 'staff' AND l.kind IN ('gift', 'reversal')
          AND (public.current_app_org_id() IS NULL OR l.org_id = public.current_app_org_id())
          AND NOT EXISTS (
              SELECT 1 FROM public.audit_logs AS a
              WHERE a.org_id = l.org_id AND a.actor_type = 'staff' AND a.request_id = l.id::text
                AND a.action = CASE l.kind WHEN 'gift' THEN 'credit.grant' ELSE 'credit.reverse' END
          )
    )
    SELECT jsonb_build_object(
        'ledgers', (SELECT count(*) FROM totals),
        'mismatched', COALESCE((SELECT jsonb_agg(m.org_id ORDER BY m.org_id) FROM mismatched AS m), '[]'::jsonb),
        'missing_audit', (SELECT n FROM unaudited)
    )
$fn$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION concord_list_expired_credit_gifts(timestamptz, uuid, uuid, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION concord_check_credit_ledgers(bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concord_list_expired_credit_gifts(timestamptz, uuid, uuid, bigint) TO concord_app;
GRANT EXECUTE ON FUNCTION concord_check_credit_ledgers(bigint) TO concord_app;

GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;
ALTER FUNCTION concord_list_expired_credit_gifts(timestamptz, uuid, uuid, bigint) OWNER TO concord_platform;
ALTER FUNCTION concord_check_credit_ledgers(bigint) OWNER TO concord_platform;
REVOKE CREATE ON SCHEMA public FROM concord_platform;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '60s';

-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_check_credit_ledgers(bigint);
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS concord_list_expired_credit_gifts(timestamptz, uuid, uuid, bigint);
DROP POLICY IF EXISTS platform_credit_audit_read ON audit_logs;
REVOKE SELECT ON audit_logs FROM concord_platform;
-- squawk-ignore ban-drop-table
DROP TABLE IF EXISTS credit_ledger;
-- squawk-ignore ban-drop-function
DROP FUNCTION IF EXISTS credit_ledger_reject_change();
