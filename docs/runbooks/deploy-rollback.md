# Runbook: Failed Deployment or Migration

**Severity:** P1 if customers are affected; otherwise P2 · **Trigger:** Argo Rollouts analysis failure, error-rate alert within 30 min of a release, PreSync migration job failed

## Symptoms

- A rollout is `Degraded` or `Paused` with a failed `AnalysisRun`.
- Argo CD application `OutOfSync` with a failed PreSync hook.

## Impact

A failed canary affects at most the canary weight (5% or 25%) before the automatic abort. A failed migration blocks the release and leaves the previous version running.

## Immediate mitigation

1. **Canary aborted automatically:** nothing urgent. Traffic is back on the stable version. Confirm error rates recovered.
2. **Bad release fully promoted:** revert the digest-bump PR in `deploy/gitops/envs/prod` (auto-merge on green). Argo CD rolls back. For immediate effect: `concordctl ops rollout undo <service>`, then merge the revert so Git matches.
3. **Staging failure:** the release does not promote. Fix forward; no rollback needed.

## Migrations

Migrations are expand/contract, so the previous application version runs correctly on the new schema.

- **Migration job failed part-way:** goose records applied versions; each migration is transactional unless marked otherwise. Fix the migration in a new release and re-run. Do not edit a migration that has run anywhere.
- **Migration succeeded, application is bad:** roll back the application only. Leave the schema.
- **Migration is harming production** (long lock, runaway backfill): cancel the backend (`pg_cancel_backend`) and stop the job. squawk and the lock-timeout setting (`lock_timeout = 5s` in every migration) should prevent this; if they did not, add the missed pattern to the lint rules.
- **Never** run a destructive down-migration in production. If data was changed wrongly, use point-in-time recovery to a scratch cluster and copy the rows back ([postgres-failover.md](./postgres-failover.md)).

## Diagnosis

- The failed analysis metric and its query; compare canary and stable pods in the `rollout` dashboard.
- Logs and traces filtered by the new version label.
- What the release contained: the Release Please changelog for the tag.

## Fix

Fix forward with a test that reproduces the failure. If the analysis itself was wrong (a noisy metric), fix the `AnalysisTemplate`; do not skip analysis to get a release out.

## Verification

- Stable version serving 100%; Git and cluster in sync.
- Error-rate and latency SLOs back to normal for 30 min.
- The release PR is annotated with the failure and the follow-up issue.
