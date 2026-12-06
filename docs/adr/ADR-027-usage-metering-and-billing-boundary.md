# ADR-027: Usage Metering & Billing Boundary

- **Status:** Accepted (billing provider: open decision)
- **Date:** 2026-12-04

## Context

Quotas, plan limits, invoices, capacity planning, and unit economics all need the same numbers: messages accepted and delivered per organization, stream, and day, plus storage. The plan had per-organization quotas but no durable usage record and no place for billing. The billing provider and pricing model are not chosen yet, and that choice must not block the build.

## Decision

1. **The Mail Core owns metering.** `concord-worker-ops` aggregates `CONCORD_EVENTS` into `usage_daily` (organization × day × stream). Counters are idempotent per event ID, so replays do not double count.
2. **Real-time quota enforcement stays in Valkey** (policy gate 6). `usage_daily` is the durable record and re-seeds the Valkey counters after a data loss.
3. **Plans are data:** `organizations.plan` selects a row in a versioned `plans.yaml` (limits for daily sends, mailboxes, storage, MCP budgets, retention bounds) shipped with the core. Changing a limit is a pull request.
4. **Billing is an adapter behind `internal/billing`** with one interface (`ReportUsage`, `SyncCustomer`, `HandleWebhook`). It runs in `concord-worker --role=ops`, reads usage through the core API, and holds no tenant database credentials. The first implementation is chosen by the end of Phase 4.
5. **Concord never stores card data.** Payment pages are hosted by the provider; Concord keeps only an opaque `billing_customer_ref`.
6. **Non-payment** moves an organization to a restricted plan through the normal quota gate. It never deletes data outside the retention policy.

## Alternatives Considered

- **Let the billing provider's metering be the source of truth:** couples quotas and dashboards to a vendor and its outages.
- **Meter from `email_events` at query time:** too slow at volume and lost when partitions expire.
- **A separate billing service with its own database:** more moving parts than a v1 needs; the adapter can be promoted to a service later without changing the interface.

## Consequences

- **Positive:** one set of numbers for quotas, invoices, and capacity; the provider can be swapped; self-hosted deployments run with billing disabled.
- **Negative / Mitigations:** daily granularity limits pricing models to per-day or per-month units (hourly counters remain in Valkey for limits); the aggregator must be exactly-once in effect (event-ID dedupe table with 48 h retention).

## Verification

A nightly reconciliation job compares `usage_daily` with counts from `email_events` and with the provider's reported usage, and alerts on a difference above 0.1%. The launch checklist requires one full billing cycle reconciled for beta tenants.

## Addendum (2026-12-06): metering runs in the Mail Core over the ledger

**Decision.** Until `concord-worker-ops` writes `email_events` from `CONCORD_EVENTS`, the usage aggregator runs as a background job of the Mail Core (`internal/core/usage.Aggregator`) and meters the ledger the core already writes: `messages` (accepted messages and bytes) and `message_events` (intake and delivery outcomes per recipient). The aggregator meters rows, not stream messages. Instead of an event-ID dedupe table with 48 h retention, each ledger row carries `metered_at`. One `SECURITY DEFINER` statement claims unmetered rows with `FOR NO KEY UPDATE SKIP LOCKED`, stamps them and adds them to `usage_daily`, so the effect is exactly once for any lateness, retry or number of replicas.

**Counters.** `usage_daily` has PLAN.md's `accepted`, `delivered`, `bounced` and `complained`, plus `messages`, `rejected`, `suppressed`, `size_bytes`, `sent` and `deferred`. `accepted` counts recipients, the unit of the daily quota. `storage_bytes` is added with the mailbox storage snapshot (Phase 4), and API and MCP call counts are not metered yet.

**Read side.** `UsageService.GetUsage`, `GET /v1/usage` and the MCP tool `usage.get` (scope `usage:read`), with ranges of at most 366 days. `GetPlanLimits` and `plans.yaml` come with the quota-gate work; `usage.Service.Totals` already returns the day and month-to-date totals it needs.

**Sandbox.** Messages submitted with a test-kind credential (`concord_test_`) and their events are stamped `metered_at` but add nothing to `usage_daily`: sandbox traffic is isolated from live data (API.md §7) and must not reach quotas, invoices or the bounce and complaint rates. The function decides by the message's credential, whose kind never changes and which is revoked, never deleted.

**Consequences.** One extra `UPDATE` per ledger row, and it is not a HOT update: `metered_at` appears in the predicate of the partial indexes the claim scans, and PostgreSQL treats predicate columns as indexed. Each stamp therefore writes a new heap tuple and a new entry in every index of the table (on `messages` its primary key, `messages_org_id_id_key`, `messages_org_created_idx` and `messages_org_idem_idx`; on `message_events` its primary key and `message_events_org_message_idx`). Heap and index writes and dead tuples on the two ledger tables roughly double, and the first deployment rewrites the whole existing ledger once, batch by batch. A lower `fillfactor` does not help, because HOT is ruled out by the index, not by page space. This is accepted for now: the ledger is small, the cost is spread over the aggregator's batches, and autovacuum keeps up at current volume (OPERATIONS.md §6 lists the bloat signals to watch). Before `messages` and `message_events` are partitioned, metering moves off per-row updates. The preferred design is an unmetered queue table that ledger writes append to in the same transaction and the metering statement deletes from, so the ledger rows are never rewritten. When the ledger moves to `email_events` partitions, the claim-count statement moves with it.
