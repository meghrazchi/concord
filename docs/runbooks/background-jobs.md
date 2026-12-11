# Runbook: Mail Core Background Job Failing

**Severity:** P2 (reputation, organization purge) / P3 (body purge, metering) · **Alerts:** `ConcordReputationErrors`, `ConcordBodyPurgeFailing`, `ConcordOrganizationPurgeFailing`, `ConcordUsageMeteringFailing`

The jobs run in every Mail Core replica: reputation windows and breaker sweeps ([DELIVERABILITY.md §4.7](../DELIVERABILITY.md#47-circuit-breakers-and-the-volume-anomaly-detector)), body purge, organization purge and usage metering ([OPERATIONS.md §6](../OPERATIONS.md#6-capacity--cost)).

## Symptoms

- `concord_reputation_errors_total{operation}` rising (`observe`, `audit`, `sweep`, `warmup`).
- `concord_body_purge_failures_total` rising while `concord_body_purge_total` stays flat. Logs: `body purge failed`, `body purge of one message failed`.
- `concord_organization_purge_failures_total` rising while `concord_organization_purge_total` stays flat. Logs: `organization purge failed` (organization ID and error). The failing step is in the error: `delete body`, `erase blobs`, `purge audit` or `purge rows`.
- `concord_usage_meter_failures_total` rising while `concord_usage_metered_total` stays flat. Log: `usage metering failed`.

## Impact

- Reputation: breakers do not see new outcomes, so a tenant with a bad list may keep sending, or a tripped breaker may not resume on time.
- Purge: message bodies are kept past their retention ([COMPLIANCE.md §3](../COMPLIANCE.md#3-data-retention-schedule)).
- Organization purge: deleted organizations keep their rows and message bodies past the 30-day grace period ([COMPLIANCE.md §3](../COMPLIANCE.md#3-data-retention-schedule)). The failed organization stays locked and is retried every pass; the others are not held up. The data other services keep about a purged organization is a separate job ([inbox-reconcile.md](./inbox-reconcile.md#purged-organizations-concordinboxorgcleanupstalled-concordinboxorgcleanupfailing)).
- Metering: billing usage falls behind; nothing is lost, rows are counted once metering resumes.

## Immediate mitigation

1. Most failures are the database or Valkey (reputation windows): check [postgres-failover.md](./postgres-failover.md) and [valkey-failover.md](./valkey-failover.md).
2. Purge failures with a healthy database: check the blob store. The organization purge also lists and deletes objects under the organization's prefix, so the blob credentials need `List` and `Delete` on the bucket.
3. A deploy in the last hour: roll it back.

## Diagnosis

1. Which job and which `operation`? Read the core's logs for the matching messages; they carry organization and message IDs only.
2. Does every replica fail, or one? One replica points at its node or network policy.
3. For metering, compare `concord_usage_meter_duration_seconds` with the interval: a pass that cannot finish in time looks like a failure loop.

## Fix

| Finding | Action |
| :--- | :--- |
| Dependency down | Restore it; every job retries on its next pass |
| A row the job cannot handle | Fix the code with a test; never edit the ledger or counters by hand |
| Metering too slow | Lower `CONCORD_USAGE_AGGREGATOR_BATCH` through values in Git |

## Verification

- The failure counter stays flat for two intervals and the work counter moves again.
- For purge: the oldest retained body is younger than its retention again.
