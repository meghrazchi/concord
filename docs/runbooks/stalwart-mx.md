# Runbook: Inbound Mail & Mailbox Access (Stalwart)

**Severity:** P1 · **Alerts:** "Inbound acceptance" SLO burn, IMAP login canary failing, MX banner canary failing, a Stalwart pod not ready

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
- Mailbox data loss on a shard: restore the Stalwart database with PITR ([postgres-failover.md](./postgres-failover.md)) and the blobs from the off-site bucket, then run `concordctl search reindex --shard <n>`.
- After `mx-dr` has been holding mail: verify it has flushed its queue to the primary once the primary is back.

## Verification

- MX banner, IMAP login, and send-and-receive canaries green.
- `mx-dr` queue empty.
- No `4xx` from internal errors for 15 min.
