# Runbook: Mail Core Degraded

**Severity:** P1 · **Alerts:** `ConcordAPIAvailabilityBurn`, `ConcordAPILatencyBurn` (send API requests), `ConcordCoreRPCAvailabilityBurn`, `ConcordSendMessageLatencyBurn` (Mail Core RPCs), `ConcordProbeAPIFailing`, `ConcordProbeAPISlow` (synthetic probe); `concord-core` readiness failures

## Symptoms

- `5xx` from `POST /v1/send/*`; SMTP submission returns `451 4.3.0`; MCP tools return internal errors.
- Core p99 above 35 ms for several minutes, or fewer than 2 ready replicas.

## Impact

Every channel depends on the core. Adapters cache authentication for 60 s and SMTP clients retry on `451`, so a short outage delays mail and does not lose it. The console is unavailable.

## Immediate mitigation

1. **Was there a rollout in the last 30 min?** Check Argo Rollouts. If yes, abort it: revert the digest PR or `concordctl ops rollout abort concord-core`. See [deploy-rollback.md](./deploy-rollback.md).
2. If pods are being OOM-killed or CPU-saturated, raise replicas through the HPA minimum in `deploy/gitops/envs/prod` (auto-merge PR), or `concordctl ops scale concord-core --min 6` for immediate effect.
3. If one dependency is failing, jump to its runbook: [PostgreSQL](./postgres-failover.md), [NATS](./nats-quorum.md), [Valkey](./valkey-failover.md), [ClamAV](./clamav-down.md).

## Diagnosis

Dashboard `core / overview`:

1. Error rate by RPC and by Connect code. `Unavailable` and `DeadlineExceeded` point to a dependency; `Internal` points to a bug.
2. Latency by span in Tempo for a slow trace: `valkey_lua_gate`, `clamav_scan`, `seaweedfs_put`, `nats_publish`, PostgreSQL queries.
3. Saturation: goroutines, GC pause, memory vs `GOMEMLIMIT`, PgBouncer wait time, connection pool usage.
4. One tenant causing it? Check top organizations by RPS; a single tenant above its rate limit should be rejected cheaply with `429`, not slow the core.

## Fix

- Bad release: roll back, then fix forward with a test that reproduces the failure.
- Load: scale out; if a tenant is the cause, lower its rate limit and contact them.
- Slow query: add the index or fix the query through a normal PR; as a stopgap, PgBouncer `pause` is **not** a mitigation for the core.

## Verification

- Burn-rate alert cleared; p99 under 35 ms for 15 min; at least 3 ready replicas across zones.
- Synthetic send-and-receive canary green.
- `concord_core_outbox_fallback_total` rate is zero and the outbox table is drained.
