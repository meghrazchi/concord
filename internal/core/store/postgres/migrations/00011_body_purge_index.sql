-- Supporting index of concord_list_purgeable_bodies (00010): per
-- organization and stream, the messages that still have a body, oldest
-- first. Partial, so it stays small: a message leaves it once its body is
-- purged, which bounds it to about 90 days of traffic. Built concurrently,
-- so this runs outside a transaction and blocks no writes; on an existing
-- ledger the first build covers every message (nothing is purged yet) and
-- shrinks as the purge job catches up.
--
-- Like 00004 and 00008: a failed CREATE INDEX CONCURRENTLY leaves an
-- INVALID index that IF NOT EXISTS would skip on the retry, so the retry
-- drops such a leftover first; the build runs without lock_timeout
-- (statement_timeout still bounds it), and Migrate refuses to finish while
-- any index is invalid.

-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
-- +goose StatementBegin
DO $drop$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_index AS i
        WHERE i.indexrelid = to_regclass('public.messages_body_retained_idx') AND NOT i.indisvalid
    ) THEN
        DROP INDEX public.messages_body_retained_idx;
    END IF;
END
$drop$;
-- +goose StatementEnd
RESET lock_timeout;
SET statement_timeout = '30min';
CREATE INDEX CONCURRENTLY IF NOT EXISTS messages_body_retained_idx
    ON messages (org_id, stream, created_at, id)
    WHERE blob_key IS NOT NULL;
RESET statement_timeout;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '5min';
DROP INDEX CONCURRENTLY IF EXISTS messages_body_retained_idx;
RESET statement_timeout;
RESET lock_timeout;
