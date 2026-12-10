# Runbook: Inbound Mail & Mailbox Access (Stalwart)

**Severity:** P1 · **Alerts:** `StalwartInstanceDown`, "Inbound acceptance" SLO burn, IMAP login canary failing, MX banner canary failing, a Stalwart pod not ready

## Symptoms

- External senders get `4xx` from `mx1`/`mx2`; mail arrives late.
- Users cannot log in over IMAP or webmail; JMAP proxy errors in `concord-api`.

## Impact

Inbound mail is deferred by senders and retried for hours to days, so short outages delay mail and do not lose it. Mailbox access is down for users on the affected shard.

## Immediate mitigation

1. **One MX node down:** nothing to do; senders use the other MX. Confirm the remaining node is healthy and not saturated.
2. **Both primary MX nodes down:** confirm `mx-dr` is accepting (it queues mail for later delivery). Senders fall back to it automatically by MX priority.
3. **Rejections caused by a dependency** (`451 4.3.0`): ClamAV down → [clamav-down.md](./clamav-down.md); PostgreSQL → [postgres-failover.md](./postgres-failover.md); blob store unreachable → check SeaweedFS health.
4. **Inbound flood or attack:** raise Stalwart's per-IP connection throttles by PR; block the worst sources at the node firewall.

## Diagnosis

- Stalwart logs by response code. `4xx` from internal errors count against the SLO; `5xx` for unknown recipients and policy do not.
- Queue of mail waiting for local delivery; disk on the mail nodes.
- Authentication failures: a spike from many IPs is credential stuffing (lockouts are automatic); a spike from one tenant after a password change is misconfigured clients.
- Shard mapping: which domains live on the affected shard (`domains.shard_id`).

## Fix

- Restart or replace the failed pod; state is in PostgreSQL and SeaweedFS, so a replacement node serves the same mailboxes.
- Corrupted local cache: delete the node-local cache volume; it rebuilds.
- Mailbox data loss on a shard: [restore](#restore) the database and the blobs, then reindex.
- After `mx-dr` has been holding mail: verify it has flushed its queue to the primary once the primary is back.

## Verification

- MX banner, IMAP login, and send-and-receive canaries green.
- `mx-dr` queue empty.
- No `4xx` from internal errors for 15 min.

## Restore

Stalwart's state is its PostgreSQL database (`stalwart-db`, CloudNativePG) and its blob bucket (`stalwart-blobs` on SeaweedFS); the pods are replaceable. The two must be restored to the same moment: the database refers to blobs by content hash, so a database newer than the blobs misses messages, and blobs newer than the database are unreferenced (harmless, collected later). Restore the database to the point you choose, and the blobs from the off-site copy (which holds every blob older than 15 minutes). Backups: [stalwart-backup.md](./stalwart-backup.md); targets: [OPERATIONS.md §3](../OPERATIONS.md#3-backup-restore--disaster-recovery).

1. **Stop Stalwart's writers.** Scale the StatefulSet to zero (`kubectl -n concord-mail scale statefulset stalwart --replicas 0`; Argo CD self-heal reverts it, so pause the `stalwart` Application first). Senders defer for hours to days; `mx-dr` keeps accepting. Also pause the reconciler's Application (`concord-inbox`), so it does not recreate principals in a half-restored database.
2. **Database.** Create a recovery cluster `stalwart-db` from the object store with the chart's `recovery` values (`method: plugin`, the Barman Cloud plugin parameters of the original, `recoveryTarget.targetTime` just before the damage, or none for the latest point) by PR to `deploy/gitops/platform/stalwart-db.values.yaml` (`cluster.mode: recovery`). The credentials secret `stalwart-db-credentials` is unchanged. For a rehearsal, restore into a scratch cluster of another name and do not touch the live one.
3. **Blobs.** Missing or damaged objects in `stalwart-blobs`: copy them back from the off-site bucket with the same tool and identities as the backup job (`rclone copy dst:<bucket>/stalwart-blobs src:stalwart-blobs`, run as a one-off Job from the CronJob's pod template with the write identity of the `stalwart` S3 user). A whole bucket is restored the same way; SeaweedFS can also serve straight from the off-site bucket in a region loss ([region-loss.md](./region-loss.md)).
4. **Start Stalwart**, then the reconciler. The reconciler is level-triggered: it recreates principals that are missing from the restored database and corrects drift from the Mail Core's state (mail received after the restore point is gone from the mailbox, but senders that never got a `250` retry it).
5. **Reindex search**: `concord-inbox reindex --org <org>` per affected organization ([search.md](./search.md#rebuild-the-index)); Meilisearch is derived data.

### ARC key

Stalwart seals the messages it forwards with an Ed25519 key (`arc_private_key` in OpenBao `concord/shared/stalwart`), selector `arc`, domain `config.arc.domain` of the environment. To create or rotate it: generate a key (`openssl genpkey -algorithm ed25519`), store the PEM in OpenBao, derive the public key and publish `arc._domainkey.<domain>` as a TXT record `v=DKIM1; k=ed25519; p=<base64 of the raw public key>` by PR to `deploy/dns`, wait for the record to be live, then bump `secretsRevision` in `deploy/gitops/envs/<env>/stalwart.values.yaml` and roll the pods one node at a time. Publish before signing: a seal that cannot be verified is ignored by receivers, so the order costs nothing.
