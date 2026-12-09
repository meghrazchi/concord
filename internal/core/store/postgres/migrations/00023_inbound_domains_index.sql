-- Supporting index of concord_inbound_domains (00022): the inbox
-- reconciler lists the enabled domains of its shard by domain ID, across
-- tenants. Built concurrently, so it runs outside a transaction and blocks
-- no writes (the same pattern as 00004).
--
-- A failed CREATE INDEX CONCURRENTLY leaves an INVALID index behind, which
-- IF NOT EXISTS would then skip on the retry. So the retry first drops such
-- a leftover, and the build itself runs without lock_timeout;
-- statement_timeout still bounds it. Migrate refuses to finish while any
-- index is invalid (migrate.go).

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
        WHERE i.indexrelid = to_regclass('public.inbound_settings_shard_idx') AND NOT i.indisvalid
    ) THEN
        DROP INDEX public.inbound_settings_shard_idx;
    END IF;
END
$drop$;
-- +goose StatementEnd
RESET lock_timeout;
SET statement_timeout = '30min';
CREATE INDEX CONCURRENTLY IF NOT EXISTS inbound_settings_shard_idx
    ON inbound_settings (shard, domain_id)
    WHERE enabled;
RESET statement_timeout;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '5min';
DROP INDEX CONCURRENTLY IF EXISTS inbound_settings_shard_idx;
RESET statement_timeout;
RESET lock_timeout;
