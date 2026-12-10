# Runbook: Credential Cache Invalidation Down

**Severity:** P2 · **Alerts:** `ConcordCredentialInvalidationDown`, `ConcordCredentialInvalidationPublishFailing`

Each core replica caches a successful `Authenticate` for 30 s. Revoking a key invalidates the revoking replica at once and publishes the key's opaque ID on the core NATS subject `core.credential.invalidate`; every replica subscribes and evicts it ([SECURITY_AND_OBSERVABILITY.md](../../SECURITY_AND_OBSERVABILITY.md), [THREAT_MODEL.md](../THREAT_MODEL.md) T6). The bus is plain (core) NATS, not JetStream: a message reaches the replicas connected at that moment.

## Symptoms

- `concord_credential_invalidation_subscribed` is 0 for a replica (`ConcordCredentialInvalidationDown`, after 5 minutes).
- `concord_credential_invalidations_published_total{result="error"}` rising (`ConcordCredentialInvalidationPublishFailing`).
- Core logs: `credential invalidation subscription failed` (the replica retries with backoff, 1 s to 30 s) or `credential invalidation not published`.
- `concord_credential_invalidation_resyncs_total` rising without a deploy: the subscription keeps dropping (reconnects, or a slow consumer).
- A tenant reports a revoked key still working, for a short while.

## Impact

No outage. A replica that is not subscribed fails safe: it serves a cached authentication for at most 5 s after it was cached (`DegradedCacheTTL`) instead of 30 s, and drops its whole cache when the subscription returns. Worst-case time a revoked key still authenticates on another replica:

| Situation | Latency |
| :--- | :--- |
| NATS healthy | Milliseconds |
| Publish failed, or the message was lost | 30 s (the cache TTL) |
| Replica knows its subscription is down | 5 s from when each entry was cached |

The cost of the degraded mode is more Argon2id verifications on the unsubscribed replica; watch its CPU if the outage is long.

## Immediate mitigation

1. If a tenant reports a leaked key still in use: revoke it (see [key-compromise.md](./key-compromise.md)); it stops working everywhere within 30 s even while this alert is firing. For an immediate stop, restart the core pods that are unsubscribed (a restart empties the cache).
2. If NATS itself is down, follow [nats-quorum.md](./nats-quorum.md). Core NATS (no JetStream) needs only a reachable server.

## Diagnosis

1. Which replicas report `concord_credential_invalidation_subscribed` 0? All of them points at NATS or the core's NATS credentials; one at that pod's network.
2. Is `CONCORD_INVALIDATION_DRIVER` set to `nats` and `CONCORD_NATS_URL` correct? Production refuses `memory`.
3. Does the NATS account allow publish and subscribe on `core.credential.invalidate` for the core's user (permission errors show as `nats async error` in the core log)?
4. Resyncs without disconnects: the subscription dropped messages (slow consumer). Check core CPU and the NATS server's `slow_consumers` counter.

## Fix

| Finding | Action |
| :--- | :--- |
| NATS unavailable | Restore it; replicas resubscribe on their own |
| Subject not allowed for the core user | Fix the NATS permissions in `deploy/gitops` and roll the change out |
| Wrong URL or credentials | Fix the value through Git and roll the core |
| Slow consumer | Reduce core CPU pressure; the handler only evicts cache entries, so a persistent drop points at a starved pod |

## Other publishers

Suspending or deleting an organization publishes `InvalidateOrg` after the change commits; deleting a domain publishes `InvalidateCredential` for each key bound to it. If a suspended organization still authenticates on one replica, treat it as the same incident: the cache entry expires within 30 seconds.

## Verification

- `concord_credential_invalidation_subscribed` is 1 on every core replica.
- `concord_credential_invalidations_published_total{result="error"}` stops rising.
- Revoke a test key through one replica: it is refused by the others at once (`concord_credential_invalidations_received_total` and `..._applied_total` rise on them).
