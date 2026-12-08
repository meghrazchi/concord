-- One pending DKIM key per domain and algorithm (00012, docs/DNS.md §2 "DKIM
-- rotation"): the DKIM rotator and a manual rotation decide under the
-- domain's row lock that no rotation is pending; this unique index makes a
-- second pending key set impossible even for a writer that skipped the
-- lock. A violation is reported as a conflict (23505).
--
-- Built concurrently, so this runs outside a transaction and blocks no
-- writes. No row is pending before 00012 (nothing created pending keys), so
-- the build cannot fail on existing data. Like 00004 and 00008: a failed
-- CREATE INDEX CONCURRENTLY leaves an INVALID index that IF NOT EXISTS
-- would skip on the retry, so the retry drops such a leftover first; the
-- build runs without lock_timeout (statement_timeout still bounds it), and
-- Migrate refuses to finish while any index is invalid.

-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
-- +goose StatementBegin
DO $drop$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_index AS i
        WHERE i.indexrelid = to_regclass('public.dkim_keys_one_pending_idx') AND NOT i.indisvalid
    ) THEN
        DROP INDEX public.dkim_keys_one_pending_idx;
    END IF;
END
$drop$;
-- +goose StatementEnd
RESET lock_timeout;
SET statement_timeout = '30min';
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS dkim_keys_one_pending_idx
    ON dkim_keys (org_id, domain_id, algorithm)
    WHERE status = 'pending';
RESET statement_timeout;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '5min';
DROP INDEX CONCURRENTLY IF EXISTS dkim_keys_one_pending_idx;
RESET statement_timeout;
RESET lock_timeout;
