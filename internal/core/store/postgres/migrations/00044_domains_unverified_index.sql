-- Supporting index of concord_unverified_domains (00043): the release job
-- scans the domains that never became active, oldest first, across tenants.
-- Partial, so it holds only those rows and shrinks as domains verify. Built
-- concurrently, so it runs outside a transaction and blocks no writes; the
-- retry handling is explained in 00004.

-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
-- +goose StatementBegin
DO $drop$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_index AS i
        WHERE i.indexrelid = to_regclass('public.domains_unverified_idx') AND NOT i.indisvalid
    ) THEN
        DROP INDEX public.domains_unverified_idx;
    END IF;
END
$drop$;
-- +goose StatementEnd
RESET lock_timeout;
SET statement_timeout = '30min';
CREATE INDEX CONCURRENTLY IF NOT EXISTS domains_unverified_idx
    ON domains (created_at, id)
    WHERE verified_at IS NULL;
RESET statement_timeout;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '5min';
DROP INDEX CONCURRENTLY IF EXISTS domains_unverified_idx;
RESET statement_timeout;
RESET lock_timeout;
