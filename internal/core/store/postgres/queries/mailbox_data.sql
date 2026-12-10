-- name: CreateMailboxDataRequest :execrows
-- Inserts only when the mailbox belongs to the tenant and the domain (a
-- foreign-key check bypasses row-level security); zero rows means the
-- mailbox is not found or a request of the kind is already pending.
INSERT INTO mailbox_data_requests (id, org_id, domain_id, mailbox_id, kind, status, requested_by, requested_at)
SELECT @id, m.org_id, m.domain_id, m.id, @kind, 'pending', @requested_by, @requested_at
FROM mailboxes AS m
WHERE m.org_id = @org_id AND m.domain_id = @domain_id AND m.id = @mailbox_id
ON CONFLICT (mailbox_id, kind) WHERE status = 'pending' DO NOTHING;

-- name: GetPendingMailboxDataRequest :one
SELECT id, org_id, domain_id, mailbox_id, kind, status, requested_by, requested_at, completed_at,
       message_count, size_bytes, download_url, expires_at, failure_code
FROM mailbox_data_requests
WHERE org_id = @org_id AND domain_id = @domain_id AND mailbox_id = @mailbox_id AND kind = @kind AND status = 'pending';

-- name: GetMailboxDataRequest :one
SELECT id, org_id, domain_id, mailbox_id, kind, status, requested_by, requested_at, completed_at,
       message_count, size_bytes, download_url, expires_at, failure_code
FROM mailbox_data_requests
WHERE org_id = @org_id AND mailbox_id = @mailbox_id AND id = @id;

-- name: ListMailboxDataRequests :many
SELECT id, org_id, domain_id, mailbox_id, kind, status, requested_by, requested_at, completed_at,
       message_count, size_bytes, download_url, expires_at, failure_code
FROM mailbox_data_requests
WHERE org_id = @org_id AND mailbox_id = @mailbox_id
  AND (requested_at, id) < (@before_requested_at::timestamptz, @before_id::uuid)
ORDER BY requested_at DESC, id DESC
LIMIT @row_limit;

-- name: ListDomainMailboxDataWork :many
-- The requests concord-inbox has to act on: pending ones, and completed
-- exports whose link has expired (the file is deleted and the request
-- marked expired).
SELECT id, org_id, domain_id, mailbox_id, kind, status, requested_by, requested_at, completed_at,
       message_count, size_bytes, download_url, expires_at, failure_code
FROM mailbox_data_requests
WHERE org_id = @org_id AND domain_id = @domain_id
  AND (status = 'pending' OR (status = 'completed' AND kind = 'export' AND expires_at <= @now))
ORDER BY requested_at, id
LIMIT @row_limit;

-- name: CompleteMailboxDataRequest :execrows
-- Moves a pending request to completed or failed; zero rows means it is
-- not found or already finished.
UPDATE mailbox_data_requests
SET status = @status, completed_at = @completed_at, message_count = @message_count, size_bytes = @size_bytes,
    download_url = sqlc.narg('download_url'), expires_at = sqlc.narg('expires_at'), failure_code = sqlc.narg('failure_code')
WHERE org_id = @org_id AND id = @id AND status = 'pending';

-- name: ExpireMailboxDataRequest :execrows
-- Moves a completed export to expired and drops its link; zero rows means it
-- is not found or not a completed export.
UPDATE mailbox_data_requests
SET status = 'expired', download_url = NULL
WHERE org_id = @org_id AND id = @id AND kind = 'export' AND status = 'completed';
