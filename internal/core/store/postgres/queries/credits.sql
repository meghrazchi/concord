-- The credit ledger (migration 00047, ADR-027). Rows are only inserted.

-- name: LockCreditLedger :exec
-- Serializes the appends of one organization's ledger until the transaction
-- ends, so balance_after cannot be computed from a stale balance.
SELECT pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended(@lock_key::text, 0));

-- name: GetCreditLedgerTotals :one
SELECT COALESCE(sum(amount), 0)::bigint AS balance, count(*)::bigint AS entries
FROM credit_ledger
WHERE org_id = @org_id;

-- name: GetCreditLedgerCurrency :one
SELECT currency FROM credit_ledger WHERE org_id = @org_id ORDER BY seq LIMIT 1;

-- name: InsertCreditEntry :one
INSERT INTO credit_ledger (id, org_id, kind, amount, currency, balance_after, actor_type, actor, reason, ticket,
                           reverses, expires_at, idempotency_key, created_at)
VALUES (@id, @org_id, @kind, @amount, @currency, @balance_after, @actor_type, @actor, @reason, @ticket,
        sqlc.narg('reverses'), sqlc.narg('expires_at'), @idempotency_key, @created_at)
RETURNING seq;

-- name: GetCreditEntry :one
SELECT id, org_id, seq, kind, amount, currency, balance_after, actor_type, actor, reason, ticket, reverses,
       expires_at, idempotency_key, created_at
FROM credit_ledger
WHERE org_id = @org_id AND id = @id;

-- name: GetCreditEntryByKey :one
SELECT id, org_id, seq, kind, amount, currency, balance_after, actor_type, actor, reason, ticket, reverses,
       expires_at, idempotency_key, created_at
FROM credit_ledger
WHERE org_id = @org_id AND idempotency_key = @idempotency_key;

-- name: GetCreditReversalOf :one
SELECT id, org_id, seq, kind, amount, currency, balance_after, actor_type, actor, reason, ticket, reverses,
       expires_at, idempotency_key, created_at
FROM credit_ledger
WHERE org_id = @org_id AND reverses = @reverses;

-- name: ListCreditEntries :many
-- Newest first, keyset on the sequence number.
SELECT id, org_id, seq, kind, amount, currency, balance_after, actor_type, actor, reason, ticket, reverses,
       expires_at, idempotency_key, created_at
FROM credit_ledger
WHERE org_id = @org_id AND seq < @before_seq::bigint
ORDER BY seq DESC
LIMIT @row_limit;

-- name: GetNextCreditExpiry :one
-- The soonest gift that has not expired or been reversed, with what is left
-- of it.
SELECT g.expires_at AS expires_at, (g.amount + COALESCE(r.amount, 0))::bigint AS remaining
FROM credit_ledger AS g
LEFT JOIN credit_ledger AS r ON r.org_id = g.org_id AND r.reverses = g.id
WHERE g.org_id = @org_id AND g.kind = 'gift' AND g.expires_at > @now::timestamptz
  AND g.amount + COALESCE(r.amount, 0) > 0
  AND NOT EXISTS (
      SELECT 1 FROM credit_ledger AS e
      WHERE e.org_id = g.org_id AND e.idempotency_key = 'expiry:' || g.id::text
  )
ORDER BY g.expires_at, g.seq
LIMIT 1;

-- name: ListExpiredCreditGifts :one
-- Cross-tenant through the SECURITY DEFINER function (the expiry job); a
-- JSON array of at most row_limit {org_id, id}.
SELECT concord_list_expired_credit_gifts(@now::timestamptz, @after_org::uuid, @after_id::uuid, @row_limit::bigint)::jsonb AS gifts;

-- name: CheckCreditLedgers :one
-- Cross-tenant through the SECURITY DEFINER function (the scheduled check).
SELECT concord_check_credit_ledgers(@row_limit::bigint)::jsonb AS result;
