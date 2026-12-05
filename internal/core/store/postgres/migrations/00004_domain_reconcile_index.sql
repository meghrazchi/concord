-- Supporting index of concord_claim_domain_checks (00003): the reconciler
-- scans the domains it checks by due time, across tenants, like
-- outbox_messages_claim_idx. Built concurrently, so it runs outside a
-- transaction and blocks no writes.

-- +goose NO TRANSACTION
-- +goose Up
-- Session settings (no transaction): reset at the end so they do not leak
-- into later migrations on the same connection.
SET lock_timeout = '5s';
SET statement_timeout = '30min';
CREATE INDEX CONCURRENTLY IF NOT EXISTS domains_next_check_idx
    ON domains (next_check_at NULLS FIRST, id)
    WHERE status IN ('pending', 'active', 'degraded_dns');
RESET statement_timeout;
RESET lock_timeout;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '5min';
DROP INDEX CONCURRENTLY IF EXISTS domains_next_check_idx;
RESET statement_timeout;
RESET lock_timeout;
