# Runbook: Scheduler (concord-scheduler → Mail Core)

**Severity:** P2/P3 · **Alerts:** `ConcordSchedulerStartLagHigh`, `ConcordSchedulerCannotClaim`, `ConcordSchedulerStaleLeases`, `ConcordScheduleRunsAbandoned`

`concord-scheduler` polls the Mail Core every `CONCORD_SCHEDULER_POLL_INTERVAL` (5 s, jittered) with `SchedulerService.ClaimDueSchedules`. The core leases each due schedule to one replica and returns a fencing token, its `lease_epoch`. The scheduler then calls `ExecuteScheduleRun` (which sends through the normal send path, so every policy gate applies) while `RenewScheduleLease` keeps the lease alive. The core owns every schedule and rejects a call whose epoch is not the current one (`LEASE_STALE`), so a replica that stalled past its lease changes and sends nothing when it wakes up. Replicas need no coordination; the two defaults run side by side.

## Symptoms

- Customers report scheduled mail that did not go out, or went out late.
- `concord_scheduler_start_lag_seconds` grows; `concord_scheduler_polls_total{result="error"}` increases.
- `concord_scheduler_stale_lease_total` or `concord_core_schedule_stale_lease_total` climbs.
- `GET /v1/schedules` shows `last_run_outcome` `abandoned` with `last_run_reason` `UNAVAILABLE`.

## Impact

A late or missed run delays mail the customer asked to send at a time; nothing is lost while the core is up, because the schedule stays due and the next claim picks it up. A cron schedule that was missed runs once when the scheduler returns, then continues on its normal slots (misfire policy: one run, never a burst). A one-off or recipient time zone schedule runs late rather than never. A run is abandoned only after five attempts that all failed `UNAVAILABLE`; a recipient time zone slot that was abandoned is closed, not retried.

## Immediate mitigation

1. **Cannot claim:** check `concord-scheduler` readiness (`/readyz`; it fails after three claims in a row fail) and its logs. A `401`/`UNAUTHENTICATED` means `CONCORD_SCHEDULER_TOKEN` differs from the core's (OpenBao `concord/shared/service-tokens` key `scheduler`), or the workload token was refused (`concord-scheduler` is allowed only the three `SchedulerService` procedures; see the allow-list in `internal/core/workloadid`). Core unreachable → [core-degraded.md](./core-degraded.md).
2. **Start lag with no claim errors:** the scheduler is saturated or the send path is slow. Check `concord_scheduler_runs_active` against `CONCORD_SCHEDULER_CONCURRENCY` and the core's send latency; add replicas or raise concurrency by pull request (`deploy/gitops/envs/<env>/concord-scheduler.values.yaml`).
3. **Abandoned runs:** the send path stayed unavailable (policy, queue or transport outage). Fix that first ([delivery-queue.md](./delivery-queue.md), [core-degraded.md](./core-degraded.md)). An abandoned one-off is not retried by itself: tell the customer, who can create it again.

## Diagnosis

- `sum by (result) (rate(concord_scheduler_polls_total[5m]))` and `sum by (outcome) (rate(concord_scheduler_runs_total[5m]))` (`outcome`: `sent`, `partial`, `failed`, `abandoned`, `error`, `stale`).
- `sum by (operation) (increase(concord_scheduler_stale_lease_total[1h]))`: `renew` means the lease expired before a renewal got through (the lease is 2 minutes, renewals every 30 s: look for core latency or network drops); `execute` means another replica took over. One or two after a deploy or a node drain are the fencing token working as designed. `concord_core_schedule_stale_lease_total{operation="lock"}` means the schedule lock in Valkey is held by another epoch: the previous run is still sending.
- If the schedule lock's backing store (the rate-limit Valkey) is down, the core logs a warning and proceeds without the lock; the epoch check in PostgreSQL still fences, so no duplicate run is accepted, and the deterministic idempotency key per recipient and due time stops a duplicate message.
- A schedule stuck in `running` with no replica working on it is recovered when its lease expires (at most 2 minutes), and the next claim re-runs it from where the completed slots stop.
- Logs carry schedule IDs and reason codes, never addresses, subjects or bodies.

## Fix

- Restore the core or the token; the next poll catches up by itself (level-triggered).
- Rotate the token: change `concord/shared/service-tokens` key `scheduler` in OpenBao, then bump `secretsRevision` in both `concord-core` and `concord-scheduler` values in one pull request.
- Never edit `schedules` rows by hand to unstick a run: pause and resume through the API, which bump the epoch and fence the old owner.

## Verification

- `concord_scheduler_polls_total{result="ok"}` rises, `concord_scheduler_start_lag_seconds` p95 falls back under 30 s.
- No new `ConcordScheduleRunsAbandoned` for an hour; the affected schedule shows its next `next_run_at` and `last_run_outcome` `sent`.
