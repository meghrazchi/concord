# ADR-004: Fair-Share Queuing & Rate Limiting with NATS JetStream + Valkey

- **Status:** Accepted
- **Date:** 2026-12-04
- **Amended by:** ADR-031 (rate limits are fixed windows, one Valkey script per policy gate)

## Context

In a multi-tenant B2B email service, one business scheduling a 500,000-recipient marketing blast must never delay another business's sub-second password-reset OTP (`noisy-neighbor problem`). Additionally, Concord needs sub-millisecond per-credential rate limiting, idempotency deduplication, and 5-minute rolling circuit-breaker counters.

## Decision

Include **NATS JetStream** and **Valkey (Redis)** in the core architecture from Day 1:

- **NATS JetStream** separates instant transactional streams (`tx.instant.<org_id>`) from marketing batch streams (`mkt.batch.<org_id>.<campaign_id>`) with built-in `Msg-Id` deduplication and fair-share per-tenant consumption.
- **Valkey** powers token-bucket rate limits, `24h` send idempotency keys, distributed scheduler leases, hot suppression caches, and rolling 5-minute bounce/complaint counters.

## Alternatives Considered

- **PostgreSQL-Only Queues (`SKIP LOCKED`):** Minimal service count, but high-churn `UPDATE/DELETE` queue workloads at B2B marketing scale create WAL/VACUUM amplification and require complex SQL to enforce fair-share scheduling across thousands of tenants.
- **Apache Kafka / RabbitMQ:** Kafka carries heavy operational/memory overhead; NATS JetStream is a single ~20 MB Go binary with native per-subject wildcards and low-latency persistence.

## Consequences

- **Positive:** Deterministic `< 1s` transactional SLA regardless of marketing backlog; ultra-lightweight Go/C footprint for both NATS and Valkey.
- **Negative / Mitigations:** Two lightweight stateful components added to deployment; mitigated by NATS & Valkey's tiny RAM usage (<100 MB combined idle) and simple 3-node clustering in production.
