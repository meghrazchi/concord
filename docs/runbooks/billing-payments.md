# Runbook: Billing Webhooks, Payment Grace, Payment Methods and Credit

**Severity:** P2 (events failing, grace check stalled, restricted surge, credit drift or stalled reconciliation) / P3 (signature failures, unmatched events, payment method drift or stale comparison, failing reconciliation or customer provisioning) · **Alerts:** `ConcordBillingWebhookSignatureFailures`, `ConcordBillingWebhookEventsFailing`, `ConcordBillingWebhookUnmatched`, `ConcordBillingGraceCheckStalled`, `ConcordBillingRestrictedSurge`, `ConcordBillingPaymentMethodDrift`, `ConcordBillingPaymentMethodCheckStalled`, `ConcordBillingCreditDrift`, `ConcordBillingCreditSyncStalled`, `ConcordBillingCreditSyncFailing`, `ConcordBillingProvisioningFailing`

The Stripe driver takes the provider's webhooks (`POST /webhooks/stripe` on the unsubscribe host of the edge role), moves an organization whose payment failed through the grace period to the `restricted` plan, and keeps the provider's payment method configuration equal to the catalog ([ADR-027](../adr/ADR-027-usage-metering-and-billing-boundary.md), [OPERATIONS.md §6](../OPERATIONS.md#billing-export-and-reconciliation)). Each grace pass also creates the Stripe customer of any organization that has none and reconciles credit: the ledger is the source of truth, ledger entries are mirrored to the Stripe customer balance, and the credit Stripe applies to invoices comes back as `usage` entries ([ADR-027 addendum](../adr/ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-24-credit-consumption-and-customer-provisioning)). The alerts exist only where `CONCORD_BILLING_DRIVER=stripe`. The usage export has its own runbook: [billing-export.md](./billing-export.md).

## Symptoms

- `concord_billing_webhook_signature_failures_total` rising; the edge answers those requests with 400.
- `concord_billing_webhook_events_total{outcome="error"}` rising: the core could not apply an event and answered 503, so Stripe retries it for up to three days.
- `concord_billing_webhook_events_total{outcome="unknown_customer"}` or `{outcome="unknown_price"}` rising.
- `concord_billing_grace_check_last_success_timestamp_seconds` older than an hour, or `concord_billing_grace_checks_total{result="error"}` rising. Log: `billing grace check failed`.
- `concord_billing_grace_transitions_total{kind="restricted"}` jumping by more than ten in an hour.
- `concord_billing_payment_method_drift` above 0, or `concord_billing_payment_method_check_last_success_timestamp_seconds` older than three days.
- `concord_billing_credit_drift_organizations` above 0 (`concord_billing_credit_drift_amount` is the size, in cents). Log: `credit balance drift between the ledger and the billing provider`, with the organization ID.
- `concord_billing_credit_sync_last_success_timestamp_seconds` older than an hour, or `concord_billing_credit_sync_total{result="error"}` rising. Log: `credit reconciliation failed`.
- `concord_billing_customer_provisioning_total{result="error"}` rising. Log: `billing customer provisioning failed`.

## Impact

- Signature failures: nothing changes. An event that does not verify is never applied.
- Events failing: an organization stays on its plan while its payment has failed (it keeps sending), or stays restricted after it paid. Nothing is lost: Stripe retries, and the event IDs make a retry apply once.
- Grace check stalled: organizations past their grace period keep their plan until the check runs again. Nobody is restricted by mistake: a check that cannot read its data restricts nobody.
- Restricted surge: many organizations send at the `restricted` plan's limits. No data is deleted; a `payment_recovered` event restores each organization's previous plan.
- Payment method drift: Checkout offers other payment methods than the catalog says, for the plan. Existing subscriptions are not affected.
- Credit drift: Stripe applies its own balance to invoices, so the customer is charged more or less than the ledger says it should be.
- Reconciliation stalled or failing: new credit does not reach Stripe (the next invoice charges the full amount) and used credit is not yet entered as `usage`. The next pass catches up; no entry is written twice.
- Provisioning failing: the organization has no Stripe customer yet. Sending is not affected; Checkout creates one when needed.

## Immediate mitigation

1. Restricted surge: check Stripe's status page first. If the provider reported failures that are not real, restore the plans by staff action: `concordctl admin org plan --plan <previous plan> <org_id>` per organization, to the plan it paid for (its audit log has a `billing.payment_failed` entry at the start of the grace period and a `billing.restricted` entry when the plan changed). The next `invoice.paid` event does the same.
2. Events failing: the retries are the mitigation. Fix the cause (diagnosis below); do not replay by hand until the core answers 2xx for the endpoint's health.
3. Everything else needs no customer mitigation.

## Diagnosis

1. Signature failures: did someone roll the signing secret in Stripe? Compare the time with `CONCORD_STRIPE_WEBHOOK_SECRET` in OpenBao `concord/shared/stripe` and the pods' rollout ([OPERATIONS.md](../OPERATIONS.md#stripe-webhook-secret-rotation)). A steady trickle from addresses that are not Stripe's is a probe: nothing to do.
2. Events failing: edge log `billing webhook core call failed` with the code, and the core's own error logs for the request. `unavailable` is the database or a replica restarting (see [postgres-failover.md](./postgres-failover.md)); `internal` after a deploy is a bug: roll back ([deploy-rollback.md](./deploy-rollback.md)).
3. Unmatched events: the event type is the metric's `type` label. `unknown_customer` with a customer the Stripe dashboard shows no `concord_org_id` metadata for was created outside Concord; ignore it, or delete it in Stripe. `unknown_price` means a Price ID is missing from `internal/core/plan/plans.yaml`: add it through a pull request. Events of a test-mode endpoint sent to the production secret fail the signature instead.
4. Grace check stalled: core log `billing grace check failed` names the stage (listing states, reading settings, changing the plan). A settings or database outage stops it by design.
5. Drift: `concordctl admin billing sync --staff <id> --dry-run` lists the plans that differ and how. A plan listed as `changed` was edited in the Stripe dashboard.
6. Stale comparison: the core log `billing payment method comparison failed` carries Stripe's error type. `authentication_error` or `permission_error` means the key was revoked or lacks the payment method configuration permission.
7. Credit drift: for the organization in the log, compare `concordctl admin credits ledger --org <id>` with the balance transactions of the customer in Stripe. Those Concord wrote carry the metadata `concord_credit_entry`. Usual causes: a balance edited in the dashboard, a credit note, a currency other than the ledger's, or a reversal or expiry of credit that was already used (Concord never takes the Stripe balance below zero).
8. Reconciliation or provisioning errors: the log line carries the error. `permission_error` means the restricted key lacks write access to customers or customer balance transactions. A pass stops after five failures in a row.

## Fix

| Finding | Action |
| :--- | :--- |
| Signing secret rolled in Stripe first | Put the new secret in OpenBao next to the old one (comma-separated), roll the core, then let the old one expire in Stripe |
| Core unavailable for events | Restore the database or the replicas; Stripe's retries apply the events |
| Unknown price | The subscription's product is not a `concord_<plan>` product of the catalog. Run `concordctl admin billing sync` and check the plan has `prices_cents` in `plans.yaml`; Stripe retries the event |
| Grace check failing on settings or database | Restore the dependency; the next pass restricts the organizations that are due |
| Mass failure that was not real | Restore the plans (above), then find why the events were misread |
| Drift | `concordctl admin billing sync --staff <id>`, then confirm with `--dry-run` that nothing differs. Stop dashboard edits: the catalog is the source of truth |
| Balance edited in Stripe | Undo it with an opposite balance adjustment in Stripe, or record it in the ledger with `concordctl admin credits grant` or `reverse` and then remove the extra credit in Stripe (a ledger entry is mirrored to Stripe by itself) |
| Used credit was reversed or expired | No money moves; record a matching `admin credits grant` with a ticket if the ledger should agree |
| API key revoked | Create a restricted key, update OpenBao `concord/shared/stripe` key `api_key`, roll the core |

## Verification

The alert resolves: `concord_billing_webhook_events_total{outcome="error"}` stops rising, `concord_billing_grace_check_last_success_timestamp_seconds` advances every ten minutes, `concord_billing_payment_method_drift` is 0 after the next comparison (or after a sync, which clears it at once), and a Stripe test event delivered from the dashboard is answered 200. For credit and provisioning, `concord_billing_credit_drift_organizations` returns to 0 after the next pass and the two last-success timestamps advance.
