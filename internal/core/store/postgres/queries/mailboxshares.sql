-- name: PutMailboxShare :execrows
-- Stores the grant only when both mailboxes belong to the tenant and to the
-- domain (a foreign-key check bypasses row-level security); zero rows means
-- one of them is not found. A second grant of the pair changes its rights.
INSERT INTO mailbox_shares (org_id, domain_id, mailbox_id, grantee_mailbox_id, rights, created_at)
SELECT shared.org_id, shared.domain_id, shared.id, grantee.id, @rights, @created_at
FROM mailboxes AS shared
JOIN mailboxes AS grantee ON grantee.org_id = shared.org_id AND grantee.domain_id = shared.domain_id
WHERE shared.org_id = @org_id AND shared.domain_id = @domain_id AND shared.id = @mailbox_id AND grantee.id = @grantee_mailbox_id
ON CONFLICT (mailbox_id, grantee_mailbox_id)
DO UPDATE SET rights = EXCLUDED.rights, created_at = EXCLUDED.created_at;

-- name: DeleteMailboxShare :execrows
DELETE FROM mailbox_shares
WHERE org_id = @org_id AND mailbox_id = @mailbox_id AND grantee_mailbox_id = @grantee_mailbox_id;

-- name: ListMailboxShares :many
SELECT org_id, domain_id, mailbox_id, grantee_mailbox_id, rights, created_at
FROM mailbox_shares
WHERE org_id = @org_id AND mailbox_id = @mailbox_id
ORDER BY created_at, grantee_mailbox_id
LIMIT @row_limit;

-- name: ListSharesGrantedTo :many
SELECT org_id, domain_id, mailbox_id, grantee_mailbox_id, rights, created_at
FROM mailbox_shares
WHERE org_id = @org_id AND grantee_mailbox_id = @grantee_mailbox_id
ORDER BY created_at, mailbox_id
LIMIT @row_limit;

-- name: ListSharesOfMailboxes :many
SELECT org_id, domain_id, mailbox_id, grantee_mailbox_id, rights, created_at
FROM mailbox_shares
WHERE org_id = @org_id AND mailbox_id = ANY(@mailbox_ids::uuid[])
ORDER BY mailbox_id, created_at, grantee_mailbox_id
LIMIT @row_limit;

-- name: CountMailboxShares :one
SELECT count(*) FROM mailbox_shares
WHERE org_id = @org_id AND mailbox_id = @mailbox_id;

-- name: CountSharesGrantedTo :one
SELECT count(*) FROM mailbox_shares
WHERE org_id = @org_id AND grantee_mailbox_id = @grantee_mailbox_id;
