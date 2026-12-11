# Runbook: Inbox Reconciler (concord-inbox → Stalwart)

**Severity:** P2/P3 · **Alerts:** `ConcordInboxReconcileStalled`, `ConcordInboxDeleteLimitReached`, `ConcordInboxReconcileErrors`, `ConcordInboxOrgCleanupStalled`, `ConcordInboxOrgCleanupFailing`

concord-inbox reads the Mail Core's desired inbox state (domains, mailboxes, aliases, catch-alls and route sinks) for its shard and applies it to Stalwart through the management API every `CONCORD_INBOX_RECONCILE_INTERVAL` (default 15s). The core owns the state; Stalwart is a cache of it.

The same role also cleans up after purged organizations (the last section): the `ConcordInboxOrgCleanup*` alerts mean data of an organization that is already gone from the core is still stored.

## Symptoms

- A new mailbox or alias cannot receive mail (`550 5.1.2` from Stalwart) or log in over IMAP, while it shows as active in the API.
- A deleted mailbox still receives mail.
- `concord_inbox_reconcile_lag_seconds` grows; `concord_inbox_reconcile_errors_total` increases.

## Impact

Mail for existing mailboxes keeps flowing: Stalwart serves what it already has. Only changes are delayed. A held-back delete leaves a mailbox in place longer than intended, which is the safe direction.

## Immediate mitigation

1. **Stalled:** check `concord-inbox` readiness (`/readyz`): the `core` check fails when the core is unreachable or the inbox token is wrong. Core down → [core-degraded.md](./core-degraded.md).
2. **Stalwart API failing** (`class` = `unavailable` or `rejected` on Stalwart operations): check the Stalwart pods ([stalwart-mx.md](./stalwart-mx.md)) and that `CONCORD_STALWART_SECRET` matches the Stalwart admin secret.
3. **Delete limit reached:** do **not** raise `CONCORD_INBOX_RECONCILE_MAX_DELETES` first. Confirm the deletes are wanted (an organization was closed, a domain removed). If the desired state is empty or wrong (core bug, wrong shard in `CONCORD_INBOX_SHARD`), fix that; the reconciler keeps holding the deletes until then.

## Diagnosis

- `sum by (op, class) (increase(concord_inbox_reconcile_errors_total[1h]))`: `op` is the Stalwart operation (`create`, `update`, `delete`, `store_list`, `report_status`) and `class` the error class (`unavailable`, `timeout`, `auth`, `invalid`, `not_found`, `conflict`, `rejected`, `limited`).
- `concord-inbox` logs carry the principal kind and error class, never addresses or secrets.
- `conflict` on create: a principal with that name exists in Stalwart but was not created by the reconciler (made by hand). Remove it in Stalwart; the next pass recreates it.
- `rejected`: Stalwart refused the request shape. Compare the Stalwart version with the pinned one (0.11.x); the management API changed between minor versions.
- Shared mailboxes (`CONCORD_INBOX_SHARED_MAILBOXES=true`): a failing grant shows as errors of `op` `update` or `share_refresh` on the shared mailbox; the digest of its shares is recorded only after the apply succeeded, so the next pass retries. `unavailable` with `auth` behind it means the master user is wrong or lacks the right to act as the mailbox (the same login the lifecycle uses). `rejected` means Stalwart refused a `Mailbox/set` `shareWith` update: compare with the pinned version, since the JMAP sharing properties are what this reconciler assumes and has not yet been run against a live 0.11.8. To switch the feature off, unset the variable; grants already in Stalwart then stay until a mailbox is deleted, so revoke them in the core first and let a pass run.

## Fix

- Restore core or Stalwart connectivity; the next pass catches up automatically (it is level-triggered, nothing is replayed).
- Wanted bulk deletes: raise `CONCORD_INBOX_RECONCILE_MAX_DELETES` by PR for one rollout, then set it back.
- Rotated secrets: update the sealed secret and restart `concord-inbox`.

## Purged organizations (`ConcordInboxOrgCleanupStalled`, `ConcordInboxOrgCleanupFailing`)

When the Mail Core purges an organization (30 days after its deletion was requested, [OPERATIONS.md §6](../OPERATIONS.md#organization-suspension-deletion-and-purge)) it deletes every row and keeps one record of the purge. Every 10 minutes the reconcile role of concord-inbox lists the records that are still open (`InboxSyncService.ListPurgedOrganizations`) and, per organization, erases its documents from the search index, deletes its attachments (`inbound/<org_id>/`) and mailbox exports (`exports/<org_id>/`) from object storage, and only then closes the record. Stalwart accounts, lists and domains of the organization are removed by the reconcile passes above, as the organization has left the desired state. Until the record is closed nothing is lost: the next pass repeats every step.

- **Symptoms:** `concord_inbox_org_cleanup_lag_seconds` above an hour; `concord_inbox_org_cleanup_errors_total{step}` increasing (`list` and `complete` are calls to the core; `search`, `attachments` and `exports` are the stores); `concord_inbox_org_cleanups_total{outcome="failed"}`. Log lines `inbox organization cleanup failed` carry the organization ID and an error class only.
- **Impact:** a purged organization's search documents, attachments and exports remain stored, which [COMPLIANCE.md §3](../COMPLIANCE.md#3-data-retention-schedule) says they are not. Nothing is served from them: no organization or mailbox of it exists in the core any more.
- **Mitigation and fix:** `list` or `complete` failing: the core is unreachable or `CONCORD_INBOX_TOKEN` is wrong ([core-degraded.md](./core-degraded.md)). `search`: the search index is down or `CONCORD_SEARCH_INDEX_KEY` is wrong ([search.md](./search.md)). `attachments` or `exports`: object storage is unreachable or the credentials lack `List` and `Delete` on the bucket; the reconcile role must have the same `CONCORD_INBOX_ATTACHMENTS`, `CONCORD_INBOX_EXPORTS`, bucket and endpoint settings as the roles that write the files, or it does not see them. The next pass retries by itself; nothing is replayed by hand.
- **Verification:** the lag gauge falls back below the interval after a pass, the error counter stops growing, and the open records are gone: ask the core's operator for `SELECT count(*) FROM purged_organizations WHERE external_cleanup_done_at IS NULL` (it is 0 when nothing is owed). Organizations purged before this cleanup existed have no record; erase them by hand once with `concord-inbox search-erase --org <org_id>` and by deleting the `inbound/<org_id>/` and `exports/<org_id>/` prefixes.

## Verification

- `concord_inbox_reconcile_lag_seconds` below 60 and falling back after each pass.
- No new `concord_inbox_reconcile_errors_total` for 30 minutes.
- The affected mailbox receives a test message and logs in over IMAP.
