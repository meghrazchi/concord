-- name: ListPurgeableBodies :many
-- Cross-tenant through the SECURITY DEFINER function (the body purge job).
SELECT p.org_id::uuid AS org_id, p.message_id::uuid AS message_id, p.stream::text AS stream, p.blob_key::text AS blob_key
FROM concord_list_purgeable_bodies(@purge_at::timestamptz, @row_limit::bigint) AS p
LIMIT @row_limit::bigint;

-- name: MarkBodyPurged :execrows
-- Applies only while the message still points at the purged body, so a
-- repeated or late call changes nothing.
UPDATE messages
SET blob_key = NULL, body_purged_at = @purged_at::timestamptz
WHERE org_id = @org_id AND id = @id AND blob_key = @blob_key::text;
