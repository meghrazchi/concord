-- Supporting index of concord_claim_domain_checks (00003): the reconciler
-- scans the domains it checks by due time, across tenants, like
-- outbox_messages_claim_idx. Built concurrently, so it runs outside a
-- transaction and blocks no writes.
--
-- A failed CREATE INDEX CONCURRENTLY leaves an INVALID index behind, which
-- IF NOT EXISTS would then skip on the retry (the planner never uses it).
-- So the retry first drops such a leftover, and the build itself runs
-- without lock_timeout: it waits for every older transaction (a pg_dump, a
-- long report), which is harmless for a concurrent build, and
-- statement_timeout still bounds it. Migrate also refuses to finish while
-- any index is invalid (migrate.go).

-- +goose NO TRANSACTION
-- +goose Up
-- Session settings (no transaction): reset at the end so they do not leak
-- into later migrations on the same connection.
SET lock_timeout = '5s';
-- +goose StatementBegin
DO $drop$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_index AS i
        WHERE i.indexrelid = to_regclass('public.domains_next_check_idx') AND NOT i.indisvalid
    ) THEN
        DROP INDEX public.domains_next_check_idx;
    END IF;
END
$drop$;
-- +goose StatementEnd
RESET lock_timeout;
SET statement_timeout = '30min';
CREATE INDEX CONCURRENTLY IF NOT EXISTS domains_next_check_idx
    ON domains (next_check_at NULLS FIRST, id)
    WHERE status IN ('pending', 'active', 'degraded_dns');
RESET statement_timeout;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '5min';
DROP INDEX CONCURRENTLY IF EXISTS domains_next_check_idx;
RESET statement_timeout;
RESET lock_timeout;
