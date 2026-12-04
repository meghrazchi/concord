# Runbook: Primary Region Loss

**Severity:** P1 · **Trigger:** the primary region or hosting account is unavailable and the provider gives no recovery estimate under 1 h

Targets: RPO ≤ 15 min, RTO ≤ 4 h ([ADR-025](../adr/ADR-025-backup-disaster-recovery-and-region-strategy.md)). The decision to fail over belongs to the incident commander, because failing back takes a planned maintenance.

## What keeps working without action

- **Inbound mail:** senders fall back to `mx-dr`, which accepts and queues.
- **Status page and DNS:** hosted outside the primary region.
- Everything else is down: API, SMTP submission, console, IMAP, MCP. Clients receive connection errors and retry.

## Procedure

1. **Declare** the incident and set the status page. Confirm the outage from outside (two vantage points) so a monitoring fault is not mistaken for a region loss.
2. **Fence the old region.** If it may come back on its own, make sure it cannot accept writes: remove its service DNS records and revoke its database credentials in OpenBao (DR copy). Two active regions would split the data.
3. **Build the cluster** in the DR region: run `infra.yml` with `region=dr`. OpenTofu creates the nodes; Talos bootstraps; Argo CD syncs the platform from Git.
4. **Restore secrets:** the standby OpenBao in the DR region already holds yesterday's snapshot; restore the latest hourly snapshot over it. Its seal OpenBao must be unsealed by three share holders if it was restarted.
5. **Restore data:**
   - PostgreSQL: CloudNativePG `bootstrap.recovery` from the off-site WAL archive to the latest point.
   - Blobs: point SeaweedFS at the off-site bucket (serve directly, then backfill local volumes).
   - NATS and Valkey start empty. Run `concordctl ops quota reseed`.
   - Meilisearch: start `concordctl search reindex --all` in the background; search is degraded until it finishes.
6. **Reconcile in-flight mail:** `concordctl ops ledger reconcile --since <last WAL time minus 1 h>` re-queues accepted messages with no final event. Recipients may see a small number of duplicates from the last minutes before the outage; this is the accepted trade-off.
7. **Switch traffic:** merge the prepared DNSControl change that points `api`, `app`, `mcp`, `smtp`, `imap`, and `mx1`/`mx2` at the DR region.
8. **Sending:** transactional mail resumes on the pre-warmed DR IPs. Marketing stays paused until volume can be raised safely; the warmup scheduler treats the DR pools as their own IPs.
9. **Flush `mx-dr`** to the restored mailboxes.

## Verification

- All synthetic canaries green from the DR region; seed-inbox test passes on the DR pools.
- Row counts and the latest `messages.created_at` match expectations for the restore point; state the actual data-loss window in the incident.
- Customers informed of the window and of possible duplicates.

## Afterwards

The DR region is now the primary. Build a new standby (either the recovered original region or a third one) before closing the incident. Failing back is a planned change, not an emergency step.
