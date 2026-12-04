# Runbook: Valkey Failover & Memory Pressure

**Severity:** P2 · **Alerts:** primary unreachable, replica not in sync, memory above 85%, `concord_ratelimit_local_fallback` active for more than 5 min

## Symptoms

- Core spans for `valkey_lua_gate` time out; the rate limiter reports local-fallback mode.
- Evictions above zero (there should be none: the instance uses `noeviction`).

## Impact

During an election (normally under 3 s) each core pod limits with a local token bucket, so limits are approximate, never unbounded. Idempotency keys written in the last second can be lost; the worker's ledger check prevents a duplicate send. Circuit-breaker counters may reset, which delays a trip by one window.

## Immediate mitigation

1. Wait 30 s for the automatic failover.
2. If no primary is elected, check that a majority of sentinels (or cluster nodes) can see each other; restart the isolated ones.
3. Memory pressure: do not flush. Raise the memory limit by PR, or scale the instance class.

## Diagnosis

- `INFO replication` and `INFO memory` on each node.
- Key growth by namespace (`idem:`, `rl:`, `cb:`, `supp:`): a missing TTL is a bug. Sample with `--bigkeys` on a replica.
- Slow Lua: `SLOWLOG GET`. The send gate must stay a single short script.

## Fix

- Recreate a broken replica (delete pod and PVC); it resyncs.
- Missing TTLs: fix in code; clean up with a scan-and-expire job on the replica set, never `KEYS`.
- After any data loss, re-seed the quota counters: `concordctl ops quota reseed` (reads `usage_daily`).

## Verification

- One primary, replica in sync, AOF enabled, memory under 70%.
- Local-fallback metric back to zero on all core pods.
- Quota counters match `usage_daily` for a sampled tenant.
