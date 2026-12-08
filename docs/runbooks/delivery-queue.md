# Runbook: Delivery Queue Failing or Dead-Lettering

**Severity:** P1 (core errors, outbox give-ups, SLO page) / P2 (dead letters) · **Alerts:** `ConcordWorkerCoreErrors`, `ConcordOutboxRelayGivingUp`, `ConcordDeliveryDeadLettered`, `ConcordDeliveryAvailabilityBurn`, `ConcordTransactionalHandoffLatencyBurn`, `ConcordOutboxRelayBurn`

How the queue works: [OPERATIONS.md §2, Delivery queue](../OPERATIONS.md#delivery-queue).

## Symptoms

- `concord_worker_deliveries_total{outcome="error"}` rising: the worker cannot get an answer from the core's `DeliveryService`.
- `concord_worker_deliveries_total{outcome=~"exhausted|rejected"}` rising: entries are copied to `CONCORD_DLQ`.
- `concord_outbox_dispatches_total{outcome="gave_up_exhausted"}` rising: the relay ran out of attempts to publish, and bounced the pending recipients.
- `concord_worker_delivery_duration_seconds{stream="transactional"}` shifting to the 5 s bucket and above: handoff to KumoMTA is slow.
- Customers report messages stuck in `queued`, or `email.bounced` webhooks with "could not be queued".

## Impact

Accepted mail is not handed to the MTA. Entries that are only retried are delayed, not lost. An `exhausted` dead letter never got its bounce, so the customer received no webhook for those recipients until it is replayed. An outbox give-up bounced the message: the customer has to resend.

## Immediate mitigation

1. If a deploy of `concord-core` or `concord-worker` started in the last hour, roll it back ([deploy-rollback.md](./deploy-rollback.md)).
2. Core errors: check `concord-core` health first ([core-degraded.md](./core-degraded.md), [service-down.md](./service-down.md)). The worker retries with backoff; it needs no action of its own.
3. Outbox give-ups or most publishes retried: NATS JetStream is refusing publishes; follow [nats-quorum.md](./nats-quorum.md).
4. Slow handoff: check KumoMTA ([kumomta-queue.md](./kumomta-queue.md)) and the core's database latency ([postgres-failover.md](./postgres-failover.md)).

## Diagnosis

1. Split by `stream` and `outcome` (dashboard "Concord / Delivery worker"): one lane or both? `error` (core) or `rejected` (malformed entries or identifiers the core refused)?
2. Worker logs: `malformed queue entry`, and the reason header `Concord-Dlq-Reason` on the dead letters (`exhausted` or `rejected`).
3. Core logs: `outbox dispatch abandoned` (with the error), `outbox claim failed`, `outbox give-up failed`.
4. Consumer lag and `CONCORD_DLQ` message count in the NATS dashboard.
5. Traces: find one `DeliverMessage` span with an error and follow it into the core.

## Fix

| Finding | Action |
| :--- | :--- |
| Core or database unavailable | Restore the core; the worker redelivers on its own |
| `exhausted` dead letters after an outage | Once fixed: `concord-worker dlq-replay -lane tx -reason exhausted -dry-run`, then without `-dry-run` (same environment as the worker). Repeat for `-lane mkt` |
| `rejected` dead letters | A bug or a deleted organization: read the reason, fix the cause in code, then replay with `-reason rejected` only if the entries are valid now |
| Outbox give-ups | Fix NATS first. The bounced messages cannot be replayed: tell the affected organizations (IDs from the logs) to resend |
| Slow handoff | Scale `concord-worker` or fix KumoMTA injection; check `concord_worker_inflight` against the lane's slots |

## Verification

- `concord_worker_deliveries_total{outcome="done"}` is the dominant outcome again; `error`, `exhausted` and `rejected` stay flat for 30 minutes.
- `CONCORD_DLQ` stops growing; replayed entries are gone from it.
- The delivery SLO burn alerts resolve.
