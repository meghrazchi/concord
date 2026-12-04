# Runbook: PostgreSQL Failover, Lag, Disk & Restore

**Severity:** P1 if no primary for more than 30 s or data is at risk; otherwise P2 · **Alerts:** CloudNativePG `ClusterNotHealthy`, replication lag, WAL archive failing, disk above 85%

## Symptoms

- Console writes fail; the core logs `SQLSTATE 57P01` or connection errors.
- `cnpg_pg_replication_lag` rising, or `cnpg_collector_last_failed_archive_time` recent.

## Impact

Cached transactional sends keep flowing through NATS during a failover. Console, domain, credential, and mailbox changes fail until a primary is available. A failover normally completes in under 10 s.

## Immediate mitigation

1. **Automatic failover in progress:** wait 60 s. Do not intervene while CloudNativePG is promoting.
2. **No primary after 60 s:** `kubectl cnpg status concord-pg -n concord-data` (read-only access is enough). If a healthy replica exists and promotion is stuck, promote it: `kubectl cnpg promote concord-pg <instance>` (needs break-glass).
3. **Disk above 90%:** expand the volume by PR to `deploy/gitops` (online resize). If WAL is piling up because archiving fails, fix archiving first (object storage credentials or reachability); do not delete WAL by hand.

## Diagnosis

- Instance states and the last failover reason in the CloudNativePG operator logs.
- Lag cause: long transactions (`pg_stat_activity`), a slow replica disk, or network.
- Disk growth: partition sizes (are `pg_partman` drops running?), bloat, WAL retention from a stuck replication slot.
- Connection exhaustion: PgBouncer `SHOW POOLS`; which service holds the connections.

## Fix

- Recreate a broken replica: delete its PVC and pod; the operator re-clones it.
- Stuck slot: drop the unused slot after confirming no consumer needs it.
- Partition maintenance failing: run `SELECT partman.run_maintenance();` as the migrator role and fix the cron job.

### Point-in-time restore (data corruption or operator error)

1. Declare an incident. Stop writes: scale `concord-core` to 0 only if continuing would make things worse.
2. Create a new cluster from the backup with `recoveryTarget.targetTime` just before the bad change (manifest in `deploy/gitops/dr/pg-restore.yaml`, applied by PR).
3. Verify the restored data with the assertions used by the weekly `dr-drill` job.
4. Either copy the affected rows back (preferred, no data loss elsewhere) or switch the core to the restored cluster by changing the service reference.
5. Messages accepted after the restore point are still in NATS and the ledger; the workers reconcile them.

## Verification

- One primary and at least one synchronous standby in different zones; lag under 1 s.
- WAL archive succeeding; last base backup under 24 h old.
- Core error rate normal; console writes work.
