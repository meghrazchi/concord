# Runbook: Billing Webhooks, Payment Grace and Payment Methods

**Severity:** P2 (events failing, grace check stalled, restricted surge) / P3 (signature failures, unmatched events, payment method drift or stale comparison) · **Alerts:** `ConcordBillingWebhookSignatureFailures`, `ConcordBillingWebhookEventsFailing`, `ConcordBillingWebhookUnmatched`, `ConcordBillingGraceCheckStalled`, `ConcordBillingRestrictedSurge`, `ConcordBillingPaymentMethodDrift`, `ConcordBillingPaymentMethodCheckStalled`

The Stripe driver takes the provider's webhooks (`POST /webhooks/stripe` on the unsubscribe host of the edge role), moves an organization whose payment failed through the grace period to the `restricted` plan, and keeps the provider's payment method configuration equal to the catalog ([ADR-027](../adr/ADR-027-usage-metering-and-billing-boundary.md), [OPERATIONS.md §6](../OPERATIONS.md#billing-export-and-reconciliation)). The alerts exist only where `CONCORD_BILLING_DRIVER=stripe`. The usage export has its own runbook: [billing-export.md](./billing-export.md).

## Symptoms

- `concord_billing_webhook_signature_failures_total` rising; the edge answers those requests with 400.
- `concord_billing_webhook_events_total{outcome="error"}` rising: the core could not apply an event and answered 503, so Stripe retries it for up to three days.
- `concord_billing_webhook_events_total{outcome="unknown_customer"}` or `{outcome="unknown_price"}` rising.
- `concord_billing_grace_check_last_success_timestamp_seconds` older than an hour, or `concord_billing_grace_checks_total{result="error"}` rising. Log: `billing grace check failed`.
- `concord_billing_grace_transitions_total{kind="restricted"}` jumping by more than ten in an hour.
- `concord_billing_payment_method_drift` above 0, or `concord_billing_payment_method_check_last_success_timestamp_seconds` older than three days.

## Impact

- Signature failures: nothing changes. An event that does not verify is never applied.
- Events failing: an organization stays on its plan while its payment has failed (it keeps sending), or stays restricted after it paid. Nothing is lost: Stripe retries, and the event IDs make a retry apply once.
- Grace check stalled: organizations past their grace period keep their plan until the check runs again. Nobody is restricted by mistake: a check that cannot read its data restricts nobody.
- Restricted surge: many organizations send at the `restricted` plan's limits. No data is deleted; a `payment_recovered` event restores each organization's previous plan.
- Payment method drift: Checkout offers other payment methods than the catalog says, for the plan. Existing subscriptions are not affected.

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

## Fix

| Finding | Action |
| :--- | :--- |
| Signing secret rolled in Stripe first | Put the new secret in OpenBao next to the old one (comma-separated), roll the core, then let the old one expire in Stripe |
| Core unavailable for events | Restore the database or the replicas; Stripe's retries apply the events |
| Unknown price | The subscription's product is not a `concord_<plan>` product of the catalog. Run `concordctl admin billing sync` and check the plan has `prices_cents` in `plans.yaml`; Stripe retries the event |
| Grace check failing on settings or database | Restore the dependency; the next pass restricts the organizations that are due |
| Mass failure that was not real | Restore the plans (above), then find why the events were misread |
| Drift | `concordctl admin billing sync --staff <id>`, then confirm with `--dry-run` that nothing differs. Stop dashboard edits: the catalog is the source of truth |
| API key revoked | Create a restricted key, update OpenBao `concord/shared/stripe` key `api_key`, roll the core |

## Verification

The alert resolves: `concord_billing_webhook_events_total{outcome="error"}` stops rising, `concord_billing_grace_check_last_success_timestamp_seconds` advances every ten minutes, `concord_billing_payment_method_drift` is 0 after the next comparison (or after a sync, which clears it at once), and a Stripe test event delivered from the dashboard is answered 200.
