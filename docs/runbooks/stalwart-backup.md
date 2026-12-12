# Runbook: Stalwart Backups (PostgreSQL and blobs)

**Severity:** P2/P3 · **Alerts:** `StalwartDatabaseBackupStale`, `StalwartDatabaseWALArchiveBacklog`, `StalwartBlobBackupStale`, `StalwartBlobRestoreTestStale`, `StalwartBlobBackupJobFailing`

What is protected, with the targets of [OPERATIONS.md §3](../OPERATIONS.md#3-backup-restore--disaster-recovery):

- **Database** (`stalwart-db`): CloudNativePG through the Barman Cloud plugin: continuous WAL archive and a daily base backup (02:10) to the bucket `<cluster>-stalwart-db` of `deploy/infra`, kept 35 days. RPO about 5 minutes, point-in-time recovery.
- **Blobs** (`stalwart-blobs` on SeaweedFS): a CronJob `stalwart-blob-backup` copies new objects every 15 minutes to `<cluster>-blobs/stalwart-blobs/`, a versioned bucket with 30-day object lock; it never deletes there. A CronJob `stalwart-blob-restore-test` runs weekly: every source object older than an hour must exist off-site with the same size, and a random sample of 1,000 is downloaded from the copy and compared byte for byte with the primary.

## Symptoms

- One of the alerts above. A backup that has not been restored by an automated job in the last 30 days counts as missing.

## Impact

None for users today. The protection against loss of the database or the bucket is reduced until fixed: the next failure is the data-loss scenario.

## Immediate mitigation

1. `StalwartDatabaseBackupStale` or `StalwartDatabaseWALArchiveBacklog`: `kubectl cnpg status stalwart-db -n concord-data`, then `kubectl -n concord-data get backup,scheduledbackup,objectstore`. Typical causes: the off-site credentials (`stalwart-db-backup-s3`, OpenBao `concord/data/stalwart-backup`), the endpoint unreachable, the plugin down (`plugin-barman-cloud` in `concord-data`). A growing WAL archive backlog also fills the database disk: [postgres-failover.md](./postgres-failover.md).
2. `StalwartBlobBackupStale` or `StalwartBlobBackupJobFailing`: `kubectl -n concord-mail get cronjob,job -l app.kubernetes.io/component=blob-backup`, then the logs of the last failed job (object names are never logged; errors name the cause: credentials, TLS to SeaweedFS, the off-site endpoint, the identity `stalwart-backup`).
3. `StalwartBlobRestoreTestStale` or a failed restore test: **treat as a failed backup.** A difference or a missing object off-site means the copy is not trustworthy: run the copy again, then the test by hand (`kubectl -n concord-mail create job --from=cronjob/stalwart-blob-restore-test manual-restore-test`) and open an incident if it still fails.

## Diagnosis

- Credentials rotated in OpenBao but not synced: `kubectl -n concord-mail get externalsecret stalwart-blob-backup`.
- Network policy: the job pods reach DNS, SeaweedFS `8443` and HTTPS on the internet only.
- Whether the primary identity can list `stalwart-blobs` (`s3_backup_access_key` in `concord/shared/stalwart`).
- Off-site bucket full or locked: object lock (30 days) blocks deletes by design; the copy never deletes.

## Fix

- Correct the credential, endpoint or policy by PR (values) or in OpenBao, let the next scheduled run succeed, or start one by hand from the CronJob.
- After a long gap the 6-hour window of the copy job does not cover everything: run a one-off job with `--max-age` raised (copy is idempotent), then the restore test.

## Verification

- A base backup newer than 36 hours and no WAL backlog (`cnpg_collector_last_available_backup_timestamp`).
- `kube_cronjob_status_last_successful_time` for both CronJobs recent; the restore test finished with no differences.
- The database restore drill ([stalwart-mx.md](./stalwart-mx.md#restore)) is done at least every 30 days; its result is committed to `drills/`.
