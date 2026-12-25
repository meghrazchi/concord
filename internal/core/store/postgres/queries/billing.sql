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

-- Payment state, webhook events and the customer lookup (migration 00045).

-- name: FindBillingCustomerOrg :one
-- Cross-tenant through the SECURITY DEFINER function: the organization that
-- owns the customer reference, or no row.
SELECT found.org_id::uuid AS org_id
FROM (SELECT concord_find_billing_customer_org(@provider::text, @customer_ref::text) AS org_id) AS found
WHERE found.org_id IS NOT NULL;

-- name: GetBillingPaymentState :one
SELECT status, failed_at, previous_plan, restricted_at
FROM billing_payment_state
WHERE org_id = @org_id;

-- name: PutBillingPaymentState :exec
INSERT INTO billing_payment_state (org_id, status, failed_at, previous_plan, restricted_at, updated_at)
VALUES (@org_id, @status, @failed_at, @previous_plan, @restricted_at, now())
ON CONFLICT (org_id) DO UPDATE
SET status = EXCLUDED.status, failed_at = EXCLUDED.failed_at, previous_plan = EXCLUDED.previous_plan,
    restricted_at = EXCLUDED.restricted_at, updated_at = now();

-- name: DeleteBillingPaymentState :exec
DELETE FROM billing_payment_state WHERE org_id = @org_id;

-- name: ListBillingPaymentStates :one
-- Cross-tenant through the SECURITY DEFINER function (the grace check); a
-- JSON array of at most row_limit states, ordered by organization.
SELECT concord_list_billing_payment_states(@status::text, @after_org::uuid, @row_limit::bigint)::jsonb AS states;

-- name: RecordBillingEvent :one
SELECT concord_record_billing_event(@provider::text, @event_id::text, @received_at::timestamptz)::boolean AS is_new;

-- name: HasBillingEvent :one
SELECT concord_has_billing_event(@provider::text, @event_id::text)::boolean AS seen;

-- name: PruneBillingEvents :one
SELECT concord_prune_billing_events(@before::timestamptz)::bigint AS removed;

-- Provisioning and credit reconciliation (migration 00052).

-- name: ListUnprovisionedBillingOrganizations :one
-- Cross-tenant through the SECURITY DEFINER function; a JSON array of at most
-- row_limit organization IDs.
SELECT concord_list_unprovisioned_billing_organizations(@provider::text, @after_org::uuid, @row_limit::bigint)::jsonb AS organizations;

-- name: ListCreditBillingCustomers :one
-- Cross-tenant through the SECURITY DEFINER function; a JSON array of at most
-- row_limit {org_id, customer_ref}.
SELECT concord_list_credit_billing_customers(@provider::text, @after_org::uuid, @row_limit::bigint)::jsonb AS customers;
