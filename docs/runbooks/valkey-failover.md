# Runbook: Valkey Failover & Memory Pressure

**Severity:** P2 · **Alerts:** primary unreachable, replica not in sync, memory above 85%, `concord_ratelimit_decisions_total{decision="error"}` above zero for more than 1 min

## Symptoms

- `concord_ratelimit_decisions_total{decision="error"}` rises and `concord_ratelimit_check_duration_seconds` p99 approaches `CONCORD_VALKEY_TIMEOUT`.
- `/readyz` of `concord-core` fails its `ratelimit` check; sends are refused with a retryable `503`/`451`.
- Evictions above zero (there should be none: the instance uses `noeviction`).

## Impact

The rate limiter fails closed: during an election (normally under 3 s) every check that needs Valkey is refused within `CONCORD_VALKEY_TIMEOUT`, and after 5 consecutive failures each core pod refuses at once for 1 s before probing again. Senders see retryable refusals; nothing is sent unlimited. (A local fallback bucket is not implemented.) Idempotency keys written in the last second can be lost; the worker's ledger check prevents a duplicate send. Circuit-breaker counters may reset, which delays a trip by one window.

## Immediate mitigation

1. Wait 30 s for the automatic failover.
2. If no primary is elected, check that a majority of sentinels (or cluster nodes) can see each other; restart the isolated ones.
3. Memory pressure: do not flush. Raise the memory limit by PR, or scale the instance class.

## Diagnosis

- `INFO replication` and `INFO memory` on each node.
- Key growth by namespace (`idem:`, `rl:`, `cb:`, `supp:`): a missing TTL is a bug (every `rl:` window hash expires at its reset). Sample with `--bigkeys` on a replica.
- Slow Lua: `SLOWLOG GET`. The send gate must stay a single short script.

## Fix

- Recreate a broken replica (delete pod and PVC); it resyncs.
- Missing TTLs: fix in code; clean up with a scan-and-expire job on the replica set, never `KEYS`.
- After any data loss, re-seed the quota counters: `concordctl ops quota reseed` (reads `usage_daily`).

## Verification

- One primary, replica in sync, AOF enabled, memory under 70%.
- `concord_ratelimit_decisions_total{decision="error"}` flat on all core pods; `/readyz` green.
- Quota counters match `usage_daily` for a sampled tenant.
