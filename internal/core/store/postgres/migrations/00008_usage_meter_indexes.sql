-- Supporting indexes of concord_meter_usage (00007): the metering pass scans
-- the messages and events not metered yet, across tenants, oldest first.
-- Partial indexes stay small: a row leaves its index once it is metered.
-- Built concurrently, so this runs outside a transaction and blocks no
-- writes; on a large existing ledger the first build covers every row
-- (nothing is metered yet) and shrinks as the aggregator catches up.
--
-- Like 00004: a failed CREATE INDEX CONCURRENTLY leaves an INVALID index
-- that IF NOT EXISTS would skip on the retry, so the retry drops such a
-- leftover first; the builds run without lock_timeout (statement_timeout
-- still bounds them), and Migrate refuses to finish while any index is
-- invalid.

-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
-- +goose StatementBegin
DO $drop$
DECLARE
    idx text;
BEGIN
    FOREACH idx IN ARRAY ARRAY['public.messages_unmetered_idx', 'public.message_events_unmetered_idx'] LOOP
        IF EXISTS (
            SELECT 1 FROM pg_catalog.pg_index AS i
            WHERE i.indexrelid = to_regclass(idx) AND NOT i.indisvalid
        ) THEN
            EXECUTE pg_catalog.format('DROP INDEX %s', idx);
        END IF;
    END LOOP;
END
$drop$;
-- +goose StatementEnd
RESET lock_timeout;
SET statement_timeout = '30min';
CREATE INDEX CONCURRENTLY IF NOT EXISTS messages_unmetered_idx
    ON messages (created_at, id)
    WHERE metered_at IS NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS message_events_unmetered_idx
    ON message_events (occurred_at, id)
    WHERE metered_at IS NULL;
RESET statement_timeout;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '5min';
DROP INDEX CONCURRENTLY IF EXISTS message_events_unmetered_idx;
DROP INDEX CONCURRENTLY IF EXISTS messages_unmetered_idx;
RESET statement_timeout;
RESET lock_timeout;
