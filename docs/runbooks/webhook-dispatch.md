# Runbook: Webhook Dispatch Failing Inside Concord

**Severity:** P2 (SLO page) / P3 · **Alerts:** `ConcordWebhookDispatchErrors`, `ConcordWebhookDispatchBurn`

Webhook signing and retries: [API.md](../API.md). Customer endpoints that fail are not this runbook: they are retried, then dead-lettered and disabled, and counted as `retry`, `dlq` and `endpoint_disabled`.

## Symptoms

- `concord_webhook_deliveries_total{outcome="error"}` rising: the dispatcher could not load the endpoint or open its signing secret.
- Core logs: `webhook endpoint lookup failed; retrying when the lease ends` (database) or `opening the webhook signing secret failed` (key manager).
- Customers report missing events while their endpoint is healthy.

## Impact

Events are delayed. A lookup error is retried when the lease ends; a secret that cannot be opened marks the attempt failed, so repeated errors push deliveries towards the dead letter and the endpoint towards being disabled.

## Immediate mitigation

1. If a deploy of `concord-core` or a key-manager change (OpenBao, KEK rotation) happened recently, roll it back.
2. Secret errors on every endpoint: check OpenBao Transit health and the core's token. Do not rotate webhook secrets while this is open.
3. Lookup errors: follow [postgres-failover.md](./postgres-failover.md).

## Diagnosis

1. Which log line dominates? Lookup (database) or secret (key manager)?
2. Errors on all organizations or one? One organization points at a corrupt or re-wrapped secret for its endpoint.
3. Compare with `concord_webhook_deliveries_total{outcome="delivered"}`: is anything still flowing?

## Fix

| Finding | Action |
| :--- | :--- |
| Database unavailable | Restore it; deliveries resume when their leases end |
| Key manager unavailable or KEK mismatch | Restore OpenBao or the previous KEK version; re-wrap only through the background job |
| One endpoint's secret is unusable | Ask the customer to rotate the endpoint's secret (console or API), which reseals it |

## Verification

- `outcome="error"` stays flat for 30 minutes and `delivered` recovers.
- Dead-lettered deliveries caused by the incident are re-sent (customers can replay them from the console).
