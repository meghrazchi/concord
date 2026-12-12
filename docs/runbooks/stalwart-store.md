# Runbook: Stalwart Storage (PostgreSQL, SeaweedFS, cache volume)

**Severity:** P1/P2/P3 · **Alerts:** `StalwartDatabaseErrors`, `StalwartBlobStoreErrors`, `StalwartDataCorruption`, `StalwartCacheVolumeFilling`

Stalwart keeps its data in PostgreSQL (database `stalwart` on the CloudNativePG cluster `stalwart-db`, apart from the tenant database) and message blobs in SeaweedFS (bucket `stalwart-blobs`, identity `stalwart`). Its node-local volume is only a cache. When a store is unreachable Stalwart answers inbound mail with `451` (the sender retries) and cannot open mailboxes.

## Symptoms

- Senders see `451`; IMAP and POP3 logins fail or hang; webmail errors.
- `stalwart_store_postgresql_error_total`, `stalwart_store_pool_error_total` or `stalwart_store_s3_error_total` increasing.
- `stalwart_store_data_corruption_total`, `_decompress_error_total`, `_deserialize_error_total` or `stalwart_queue_blob_not_found_total` increasing (any of these is `StalwartDataCorruption`, P1).

## Impact

Errors on the stores defer inbound mail (delay, not loss, for senders that retry) and stop mailbox access. Corruption or a missing blob means stored mail may be lost: treat it as data loss until proven otherwise.

## Immediate mitigation

1. **Database errors:** check `stalwart-db` (`kubectl cnpg status stalwart-db -n concord-data`) and follow [postgres-failover.md](./postgres-failover.md) for failover, lag and disk (the cluster name there is `stalwart-db`). Check `stalwart-db-server-tls` is valid (a failed TLS verification shows as store errors).
2. **Blob store errors:** follow [blob-store.md](./blob-store.md) for SeaweedFS health; check the `stalwart` identity in `seaweedfs-s3-config` still allows bucket `stalwart-blobs` (`Read`, `Write`, `List`, `Delete`); a missing `List` shows as `403` for missing objects.
3. **Corruption or missing blobs:** do not restart in a loop and do not delete anything. Find the affected pod and mailbox from the logs, pause the reconciler's deletes if a delete is suspected (`ConcordInboxDeleteLimitReached` context), and start the restore decision: blobs are copied off-site every 15 minutes and versioned ([stalwart-backup.md](./stalwart-backup.md)); the database has point-in-time recovery.
4. **Cache volume filling:** the volume holds only a cache and spool; free space by deleting the pod's PVC once the pod is drained (it rebuilds), or enlarge `persistence.size` by PR.

## Diagnosis

- Stalwart logs by `store.*` error code on the affected node (`kubectl -n concord-mail logs stalwart-<n> -c stalwart`).
- Whether only one node errors (its network path or a node-local problem) or all (the store).
- Connection exhaustion on `stalwart-db`: `config.postgres.maxConnections` times the number of pods against the cluster's `max_connections`.
- `stalwart_store_blob_read_time_seconds` and `_write_time_seconds` rising before the errors: SeaweedFS saturation.

## Fix

- Restore the failing store; Stalwart reconnects without a restart.
- Lost blobs or database state: [stalwart-mx.md](./stalwart-mx.md#restore) (restore procedure and the reindex that follows).

## Verification

- The error counters flat for 30 minutes; IMAP login and send-and-receive canaries green.
- For corruption: the affected mailbox's messages open, and the blob count in the bucket matches the database (spot check of a sample).
