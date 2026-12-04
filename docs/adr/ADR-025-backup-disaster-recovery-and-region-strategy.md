# ADR-025: Backup, Disaster Recovery & Region Strategy

- **Status:** Accepted
- **Date:** 2026-12-04
- **Extends:** ADR-010
- **Amended by:** ADR-029 (on Hetzner the three zones are the `eu-central` locations, and the "second region" is a second provider)

## Context

[ADR-010](./ADR-010-high-availability-performance-and-resilience.md) covers failures inside a cluster (pod, node, zone). It does not say what happens when a whole region, the hosting account, or a stateful system's data is lost, and only PostgreSQL had a tested restore. Email adds two constraints: inbound mail must not bounce during an outage, and egress IPs (with their reputation) are tied to a provider and region.

## Decision

1. **One active region across three zones, plus a warm data copy in a second region.** No active-active in v1.
2. **Targets:** zone loss is absorbed with no data loss. Region loss: RPO ≤ 15 min for durable data, RTO ≤ 4 h to full service.
3. **Per-system method** as listed in [docs/OPERATIONS.md §3](../OPERATIONS.md#3-backup-restore--disaster-recovery): CloudNativePG WAL archiving, SeaweedFS async replication to a versioned object-locked bucket, hourly OpenBao raft snapshots restored daily into a standby OpenBao in the DR region. NATS, Valkey, Meilisearch, and the KumoMTA spool are **rebuilt, not restored**; the message ledger lets workers re-inject anything lost in flight.
4. **A secondary MX in the DR region** (a minimal Stalwart in store-and-forward mode) keeps accepting inbound mail during a regional outage.
5. **A small set of pre-warmed egress IPs in the DR region** carries a trickle of transactional traffic continuously, so that transactional sending can resume from there without a cold start.
6. **Restore tests are scheduled jobs** (weekly PostgreSQL PITR, monthly blob sample, quarterly OpenBao, twice-yearly full region rebuild from Git). An unverified backup raises an alert.
7. Backups are written with a write-only role, encrypted, object-locked for 30 days, and expire after 35 days.

## Alternatives Considered

- **Active-active multi-region:** needs multi-master PostgreSQL or per-region tenancy, cross-region NATS, and doubles cost. Not justified before there is revenue that demands it.
- **Backups only, no DR region presence:** cheapest, but inbound mail would bounce after senders' retry windows and sending would restart on cold IPs.
- **Managed database and object storage:** ruled out by [ADR-028](./ADR-028-self-managed-infrastructure.md); the platform is self-managed.

## Consequences

- **Positive:** every stateful system has a stated RPO/RTO and a tested path; inbound mail survives a region loss; ransomware and operator error are covered by object lock and PITR.
- **Negative / Mitigations:** a region loss still means up to 4 h without the API and console (stated in the SLA); the DR footprint (secondary MX, a few IPs, storage) costs roughly 10–15% of the primary; rebuild drills take engineering time twice a year.

## Verification

`concord_backup_last_verified_seconds` per system with a P2 alert; drill results are committed to `docs/runbooks/drills/`; `make launch-check` fails if any restore test is older than 30 days.
