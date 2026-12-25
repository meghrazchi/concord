-- name: CreatePrivacyExport :execrows
INSERT INTO privacy_exports (id, org_id, subject, subject_user_id, requested_by, status, lease_until, created_at)
VALUES (@id, @org_id, @subject, @subject_user_id, @requested_by, 'pending', @created_at, @created_at)
ON CONFLICT (org_id, subject, COALESCE(subject_user_id, '00000000-0000-0000-0000-000000000000'::uuid))
    WHERE status = 'pending'
DO NOTHING;

-- name: GetPendingPrivacyExport :one
SELECT * FROM privacy_exports
WHERE org_id = @org_id AND subject = @subject AND status = 'pending'
  AND subject_user_id IS NOT DISTINCT FROM sqlc.narg('subject_user_id')::uuid;

-- name: GetPrivacyExport :one
SELECT * FROM privacy_exports WHERE org_id = @org_id AND id = @id;

-- name: ListPrivacyExports :many
SELECT * FROM privacy_exports
WHERE org_id = @org_id
  AND ((@include_organization::boolean AND subject = 'organization')
       OR subject_user_id = sqlc.narg('subject_user_id')::uuid)
  AND (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid)
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: ClaimPrivacyExports :many
-- Cross-tenant through the SECURITY DEFINER function (the runner).
SELECT * FROM concord_claim_privacy_exports(@claimed_at::timestamptz, @lease_until::timestamptz, @row_limit::bigint)
ORDER BY created_at, id
LIMIT @row_limit::bigint;

-- name: FinishPrivacyExport :execrows
UPDATE privacy_exports
SET status = @status, blob_key = @blob_key, size_bytes = @size_bytes, completed_at = @completed_at,
    expires_at = @expires_at, failure_code = @failure_code, lease_until = @lease_until
WHERE org_id = @org_id AND id = @id AND attempts = @attempts;
