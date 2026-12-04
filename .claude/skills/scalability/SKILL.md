---
name: scalability
description: Scalability and performance review checklist for Concord services. Use when designing or changing any hot path (send intake, SMTP submission, workers, search, DNS reconciler), adding a database query, queue consumer, cache, or background job, or when the user asks about throughput, latency, load, capacity, or scaling.
---

# Concord scalability skill

Apply this checklist to every design or code change that touches a request path, a queue, or a datastore. Report findings as **must fix / should fix / ok**, each with a file:line reference.

## 1. Statelessness & horizontal scale

- Services other than the data tier must be stateless. Nothing in local memory may be the only copy (an L1 cache is fine if invalidated through NATS `cache.invalidate.*`).
- No in-process singletons that assume one replica. Leader work (scheduler, DNS drift loop) uses **fenced leases** (`lease_epoch`) or sharded ownership.
- Every service must be able to run with `replicas >= 2` behind a PodDisruptionBudget.

## 2. Mail Core boundary cost

- Adapters call `concord-core` through the generated Connect client with a **shared** `http.Client` (HTTP/2, keep-alive). Never create a client per request.
- Batch where the API allows it (`RecordDeliveryEvents` takes batches; never call it per event).
- Set deadlines on every outbound call: `context.WithTimeout`, so the budget propagates through Connect.

## 3. Database (PostgreSQL 18 via PgBouncer, transaction mode)

- Hot paths (send, authenticate) must not hit PostgreSQL in steady state. Use the L1 Ristretto cache and the L2 Valkey Lua gate (ARCHITECTURE §4.1).
- Every `:many` query has `LIMIT` and keyset pagination (no `OFFSET` on large tables). Every predicate has a supporting index starting with `org_id`.
- No session-level state (`SET` without `LOCAL`, advisory session locks, prepared statements outside pgx's cache mode for PgBouncer).
- High-volume writes use `pgx.CopyFrom` micro-batches (≤ 1,000 rows or 250 ms).
- Run `EXPLAIN (ANALYZE, BUFFERS)` for any new query on tables expected to exceed 1M rows, and paste the plan in the PR.
- Migrations follow expand/contract and must pass squawk: no long locks, `CREATE INDEX CONCURRENTLY`.

## 4. Queues (NATS JetStream)

- Separate lanes: transactional (`CONCORD_TX`) never shares consumers with marketing (`CONCORD_MKT`).
- Consumers use pull + `Fetch` batches, `MaxAckPending` bounded, explicit ack **after** durable side effects, idempotent handlers (`Nats-Msg-Id` / `message_id` dedupe).
- Fair share: per-org concurrency caps in marketing workers.
- KEDA scales on consumer lag. Define the lag target in the Helm values.
- Poison messages: `MaxDeliver` + DLQ subject + metric + alert.

## 5. Memory & streaming

- Never buffer whole messages or attachments. Stream with `io.Reader`/`io.Pipe`, and use pooled 64 KB buffers (`sync.Pool`).
- Bound every input: max message size, max recipients, max header count, max JSON body (`http.MaxBytesReader`).
- `GOMEMLIMIT` comes from the cgroup limit. Watch allocations in Pyroscope for any new hot path.

## 6. Backpressure & overload

- Rate limit at the edge (Valkey sliding window per credential/org) **and** protect the core with a concurrency limiter (bulkhead).
- Under overload, fail fast with retryable errors: HTTP `429/503` + `Retry-After`, SMTP `451 4.7.1`, Connect `ResourceExhausted`/`Unavailable`.
- Circuit breakers (`failsafe-go`) around ClamAV, Meilisearch, KumoMTA injection, and DNS providers. Define the degraded behavior from ARCHITECTURE §5.

## 7. Verify with numbers

- Add or extend a k6 scenario in `test/load/` with thresholds for the SLO (intake p99 < 35 ms, search p99 < 45 ms, tx end-to-end p99 < 1 s).
- Add Go benchmarks (`b.Loop()`) for CPU-heavy code (MIME build, DKIM sign, AST compile) and compare with `benchstat` in the PR.
- Size the change: estimate RPS, rows/day, and bytes/day at Tier M (30M emails/month) and state the bottleneck.
