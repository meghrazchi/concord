# Runbook: Mailbox Lifecycle (retention purge, erase and export)

**Severity:** P2/P3 · **Alerts:** `ConcordInboxLifecycleStalled`, `ConcordInboxLifecycleErrors`, `ConcordInboxDataRequestFailed`

The Mail Core owns each mailbox's retention period (`retention_days`, 0 keeps everything) and the erase and export requests ([COMPLIANCE.md](../COMPLIANCE.md#mailbox-retention-erasure-and-export), [INBOX.md §9](../INBOX.md#9-retention-and-deletion)). The lifecycle loop of `concord-inbox` (reconcile role, `CONCORD_INBOX_LIFECYCLE=true`) carries them out every `CONCORD_INBOX_LIFECYCLE_INTERVAL` (default 10 minutes): it destroys mail older than the retention in Stalwart and in the search index, erases a mailbox on request, writes an export as an mbox file into the export bucket and deletes the file when its 24 hour link has expired. It acts as Stalwart's master user, and only on what the core lists as work.

## Symptoms

- `ConcordInboxLifecycleStalled`: `concord_inbox_lifecycle_lag_seconds` above one hour: no pass has completed without a failure.
- `ConcordInboxLifecycleErrors`: `concord_inbox_lifecycle_errors_total` grows for an hour, split by `operation` (`list_work`, `list_mailboxes`, `purge`, `purge_index`, `erase`, `erase_index`, `export_temp`, `export_read`, `export_store`, `export_limit`, `export_delete`, `complete_request`) and `error_class`.
- `ConcordInboxDataRequestFailed`: `concord_inbox_lifecycle_requests_total{outcome="failed"}` grew. A request failed for good: `mailbox_missing` (the mailbox has no account on the server) or `export_failed` (a message larger than the reader's cap, an export above `CONCORD_INBOX_EXPORT_MAX_BYTES`, or no export store).
- A customer reports an erase or export request still `pending`, or an export link that no longer works.

## Impact

Mail stays on the server (and in the search index) longer than its retention until the loop runs again; an erase or export request waits. This is a retention and erasure obligation ([COMPLIANCE.md](../COMPLIANCE.md)), not an availability one: delivery, IMAP, JMAP and search keep working. Nothing is destroyed by a failing loop: a failed destroy leaves the mail in place and the request pending.

## Immediate mitigation

1. Check that `concord-inbox-reconciler` runs and is ready (`/readyz`, check `core`). The loop runs only in that singleton.
2. `class` / `error_class` `auth`: the inbox token is wrong or the master user was removed or rotated in Stalwart. Check `CONCORD_STALWART_MASTER_USER` and `CONCORD_STALWART_MASTER_SECRET` against Stalwart.
3. `unavailable` or `timeout` on `purge`, `erase` or `export_read`: Stalwart is down or slow ([stalwart-mx.md](./stalwart-mx.md)). On `purge_index` or `erase_index`: Meilisearch ([search.md](./search.md)). On `export_store` or `export_delete`: the export bucket or its credentials.
4. Do not delete mail by hand to catch up: the loop is idempotent and resumes by itself. A purge is bounded per mailbox and pass (`CONCORD_INBOX_LIFECYCLE_BATCH_SIZE` messages per call, at most 50 calls), so a mailbox with years of mail beyond a new retention takes several passes.

## Diagnosis

- `sum by (operation, error_class) (increase(concord_inbox_lifecycle_errors_total[1h]))` tells which step fails and why. `invalid` is a refusal by the core or the server; the loop never logs addresses, messages or download links, only the class.
- `concord_inbox_retention_purged_messages_total` rate: zero while mailboxes have a retention means nothing is old enough, or the loop is off (`CONCORD_INBOX_LIFECYCLE` unset: the lag gauge is then absent too).
- `concord_inbox_lifecycle_requests_total` by `kind` and `outcome` (`completed`, `failed`, `expired`, `retry`): `retry` means the request stayed pending and is attempted again next pass.
- The requests and their `failure_code` are in the API (`GET /v1/domains/{domain}/mailboxes/{mailbox}/data-requests`); every outcome is also in the audit log (`inbox.mailbox_erase_done`, `inbox.mailbox_export_done`, `inbox.mailbox_export_expired`, `inbox.mailbox_data_failed`).
- `export_limit` errors: a message exceeded the reader's cap (`mailread/jmap` `MaxBytes`, default 25 MiB) or the export exceeded `CONCORD_INBOX_EXPORT_MAX_BYTES` (default 2 GiB).

## Fix

| Finding | Action |
| :--- | :--- |
| Master user missing, rotated or wrong | Provision it in Stalwart, update the secret, restart `concord-inbox-reconciler` |
| Stalwart, Meilisearch or the bucket unreachable | Restore it; the next pass catches up, nothing is replayed |
| `mailbox_missing` | The mailbox has no account on the server (never provisioned, or already deleted). Nothing to erase or export; tell the requester |
| `export_failed`, a message above the cap | Raise the cap for one rollout through Git, then ask the customer to request the export again; or export the mailbox with IMAP |
| `export_failed`, above `CONCORD_INBOX_EXPORT_MAX_BYTES` | Raise it through Git for one rollout, and request the export again |
| `export_failed` because no export store is configured | Set `CONCORD_INBOX_EXPORTS=s3` and `CONCORD_INBOX_EXPORT_S3_BUCKET` through Git (the endpoint must be reachable by customers: the links are signed for it) |
| Mail kept after a retention was shortened | Wait for the passes; check `concord_inbox_retention_purged_messages_total` keeps growing |

A failed request is not retried by the loop. The customer files a new request (the old one stays as the record).

## Verification

- `concord_inbox_lifecycle_lag_seconds` below `3 x` the interval and resetting after each pass.
- No new `concord_inbox_lifecycle_errors_total` for an hour.
- The request shows `completed` (an export with a download URL, expiring in 24 hours) and the audit log holds its completion entry.
- After an export expires: the request shows `expired`, the object is gone from the bucket (the bucket `concord-mailbox-exports` has a 3-day TTL in `deploy/gitops/platform/seaweedfs.values.yaml`, the backstop).
