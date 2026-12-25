-- The staff audit view lists events of every organization by time
-- (concord_list_platform_audit, 00048). Built concurrently, so it runs
-- outside a transaction and blocks no writes; the retry handling is
-- explained in 00004.

-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
-- +goose StatementBegin
DO $drop$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_index AS i
        WHERE i.indexrelid = to_regclass('public.audit_logs_occurred_idx') AND NOT i.indisvalid
    ) THEN
        DROP INDEX public.audit_logs_occurred_idx;
    END IF;
END
$drop$;
-- +goose StatementEnd
RESET lock_timeout;
SET statement_timeout = '30min';
CREATE INDEX CONCURRENTLY IF NOT EXISTS audit_logs_occurred_idx
    ON audit_logs (occurred_at DESC, id DESC);
RESET statement_timeout;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '5min';
DROP INDEX CONCURRENTLY IF EXISTS audit_logs_occurred_idx;
RESET statement_timeout;
RESET lock_timeout;
