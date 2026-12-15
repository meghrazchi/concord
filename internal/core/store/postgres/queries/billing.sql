-- Billing export ledger and customers (migration 00040, ADR-027).

-- name: ListBillingBalances :one
-- Cross-tenant through the SECURITY DEFINER function (the billing exporter);
-- a JSON array of at most row_limit balances, ordered by organization, day.
SELECT concord_list_billing_balances(
    @from_day::date, @to_day::date, @only_open::boolean, @after_org::uuid, @after_day::date, @row_limit::bigint)::jsonb AS balances;

-- name: RecordBillingExport :execrows
-- One row per revision: a second writer of the same revision inserts nothing.
INSERT INTO billing_exports (org_id, usage_day, metric, revision, quantity, idempotency_key, provider, exported_at)
VALUES (@org_id, @usage_day, @metric, @revision, @quantity, @idempotency_key, @provider, @exported_at)
ON CONFLICT DO NOTHING;

-- name: GetBillingCustomer :one
SELECT customer_ref FROM billing_customers WHERE org_id = @org_id;

-- name: UpsertBillingCustomer :exec
INSERT INTO billing_customers (org_id, customer_ref, provider, synced_at)
VALUES (@org_id, @customer_ref, @provider, @synced_at)
ON CONFLICT (org_id) DO UPDATE
SET customer_ref = EXCLUDED.customer_ref, provider = EXCLUDED.provider, synced_at = EXCLUDED.synced_at;
