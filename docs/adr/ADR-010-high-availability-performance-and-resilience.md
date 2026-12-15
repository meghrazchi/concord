# ADR-010: High-Performance Send Hot Path, Transactional Outbox & HA Resilience

- **Status:** Accepted
- **Date:** 2026-12-04
- **Amended by:** ADR-031 (until the combined gate is built, each rate limit is its own fixed-window script round trip)

## Context

At high B2B scale, synchronous PostgreSQL lookups on every `POST /v1/send/transactional` call create tail-latency spikes and connection contention, while relying solely on a single queue broker without fallback risks `5xx` errors or dropped OTPs during a broker quorum blip. Likewise, one-by-one webhook `INSERT`s saturate disk IOPS during million-recipient marketing blasts.

## Decision

1. **Two-Tier Hot-Path Caching (`< 35ms p99` intake):**
   - **L1 In-Process Cache (`Ristretto` in Go):** Caches active credential hashes, verified domain states, and compiled templates (`60s` TTL) with `< 2ms` cluster-wide NATS pub/sub invalidation (`cache.invalidate.*`).
   - **L2 Single-RTT Valkey Lua Gate:** Combines idempotency check-and-set, sliding-window rate limiting, circuit-breaker status, and hot suppression lookup into a single `EVALSHA` round-trip.
2. **NATS JetStream `R=3` + PostgreSQL ACID Outbox Fallback:**
   - Primary intake publishes to 3-node RAFT-replicated NATS JetStream (`Msg-Id` deduplicated). If NATS quorum degrades (`> 150ms` or unavailable), `concord-core` automatically falls back to inserting into PostgreSQL's WAL-backed `outbox_messages` table and drains back to NATS upon recovery—guaranteeing **`0` lost messages**.
3. **`PgBouncer` Transaction Pooling + `SET LOCAL` RLS:**
   - Multiplex 10,000+ Go/Stalwart connections over ~150 physical PostgreSQL backends via `PgBouncer` (`pool_mode = transaction`), paired strictly with transaction-scoped `SET LOCAL app.current_org_id` so tenant context never leaks across pooled connections.
4. **Write Coalescing & Versioned Scan Caching:**
   - `concord-worker-ops` batches `email_events` via `pgx.CopyFrom` (`1,000` rows or `250ms`), achieving `50,000+ events/sec` on PostgreSQL before requiring ClickHouse.
   - Clean `ClamAV` attachment scans are cached in Valkey by `scan:clean:<clamav_db_version>:<sha256>` so shared campaign attachments are scanned once per signature release.
5. **Fenced Distributed Scheduling:**
   - `schedules` rows carry a monotonically increasing `lease_epoch` fencing token alongside Valkey locks to prevent split-brain duplicate campaign dispatches.

## Consequences

- **Positive:** Sub-10ms `p50` API intake with zero PostgreSQL reads on steady-state sends; immunity to single-node crashes across Go, Postgres (CloudNativePG), NATS, Valkey, ClamAV, and Meilisearch; `RPO < 60s` / `RTO < 10m` with `pgBackRest` WAL streaming to Cloudflare R2.
- **Negative / Mitigations:** Cache invalidation bugs could briefly serve stale credential states (max `60s`); mitigated by mandatory NATS invalidation broadcasts on every credential revocation or circuit-breaker trip plus Valkey's authoritative L2 gate check on every send.

## Addendum (2026-12-11): one worker binary with lanes

The decision above describes separate `concord-worker-tx`, `concord-worker-mkt` and `concord-worker-ops` processes. What is built is one binary, `cmd/worker` (`concord-worker`, `internal/worker`), that runs a lane per stream: a transactional lane (`CONCORD_TX`) and a marketing lane (`CONCORD_MKT`) with weighted fair share per organization, each with its own concurrency slots, and the marketing lane yields to a busy transactional lane. The duties named for `concord-worker-ops` that exist today (the message ledger, bounce handling, suppression, metering) run in the Mail Core ([ADR-027](./ADR-027-usage-metering-and-billing-boundary.md) addendum). The `COPY` micro-batching of `email_events` is not built yet. If the lanes ever need separate CPU quotas, they can be split into deployments of the same binary without changing the queue contract.

## Addendum (2026-12-15): fenced scheduling as built

Decision 5 is implemented by `concord-scheduler` (`cmd/scheduler`, `internal/scheduler`) and the core's `internal/core/schedule`. It differs from the sketch in three ways. The scheduler is a stateless poller, not a database client: it asks the core for due schedules (`SchedulerService`, a service-token and workload-identity gated RPC set) and the core owns every transition, so replicas scale out with no coordination instead of one per shard. The fencing token is `schedules.lease_epoch`, bumped when a row is claimed and compared inside the SQL statement of every fenced update (a stale one is `LEASE_STALE`, HTTP 409, never shown to customers); pausing or canceling a running schedule bumps it too, which fences the run in flight. The Valkey lock (key: the schedule ID, owner: the epoch, on the rate-limit driver) is only a first line: if Valkey is down the core logs and proceeds, because the epoch check alone prevents a duplicate transition, and each message carries a deterministic idempotency key derived from the schedule, the due time and the recipient. Campaign fan-out is not part of this change; schedules send transactional messages only.
