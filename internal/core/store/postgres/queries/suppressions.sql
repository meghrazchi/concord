-- Blocking order (ports.SuppressionStore.FindSuppression): the tenant's entry
-- for exactly the stream, the tenant's every-stream entry, any other entry of
-- the tenant (only matched when the lookup is for every stream, transactional
-- first), then a platform-wide entry.

-- name: AddSuppression :exec
INSERT INTO suppression_list (id, org_id, domain_id, email, reason, stream, source_detail, created_at)
VALUES (@id, @org_id, NULL, @email, @reason, @stream, sqlc.narg('source_detail'), @created_at);

-- name: FindSuppression :one
SELECT id, org_id, email, reason, stream, source_detail, created_at
FROM suppression_list
WHERE email = @email::citext
  AND domain_id IS NULL
  AND ((org_id = sqlc.narg('org_id')::uuid AND (stream = @stream::text OR stream = 'all' OR @stream::text = 'all'))
       OR (org_id IS NULL AND stream = 'all'))
ORDER BY
    CASE WHEN org_id IS NULL THEN 3 WHEN stream = @stream::text THEN 0 WHEN stream = 'all' THEN 1 ELSE 2 END,
    CASE stream WHEN 'transactional' THEN 0 ELSE 1 END
LIMIT 1;

-- name: FindSuppressions :many
SELECT DISTINCT ON (q.lookup)
    q.lookup::text AS lookup, s.id, s.org_id, s.email, s.reason, s.stream, s.source_detail, s.created_at
FROM unnest(@emails::text[]) AS q (lookup)
JOIN suppression_list AS s
  ON s.email = q.lookup::citext
 AND s.domain_id IS NULL
 AND ((s.org_id = sqlc.narg('org_id')::uuid AND (s.stream = @stream::text OR s.stream = 'all' OR @stream::text = 'all'))
      OR (s.org_id IS NULL AND s.stream = 'all'))
ORDER BY
    q.lookup,
    CASE WHEN s.org_id IS NULL THEN 3 WHEN s.stream = @stream::text THEN 0 WHEN s.stream = 'all' THEN 1 ELSE 2 END,
    CASE s.stream WHEN 'transactional' THEN 0 ELSE 1 END
LIMIT 1000;

-- name: RemoveSuppression :execrows
DELETE FROM suppression_list
WHERE org_id = @org_id AND domain_id IS NULL AND email = @email::citext AND stream = @stream;

-- name: ListSuppressions :many
SELECT id, org_id, email, reason, stream, source_detail, created_at
FROM suppression_list
WHERE org_id = @org_id
  AND (@reason::text = '' OR reason = @reason::text)
  AND (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: AddGlobalSuppression :one
SELECT concord_add_global_suppression(@id::uuid, @email::text, @reason::text, sqlc.narg('source_detail')::text, @created_at::timestamptz)::bigint AS inserted;

-- name: RemoveGlobalSuppression :one
SELECT concord_remove_global_suppression(@email::text)::bigint AS deleted;
