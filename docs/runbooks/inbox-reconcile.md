# Runbook: Inbox Reconciler (concord-inbox → Stalwart)

**Severity:** P2/P3 · **Alerts:** `ConcordInboxReconcileStalled`, `ConcordInboxDeleteLimitReached`, `ConcordInboxReconcileErrors`

concord-inbox reads the Mail Core's desired inbox state (domains, mailboxes, aliases, catch-alls and route sinks) for its shard and applies it to Stalwart through the management API every `CONCORD_INBOX_RECONCILE_INTERVAL` (default 15s). The core owns the state; Stalwart is a cache of it.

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

## Verification

- `concord_inbox_reconcile_lag_seconds` below 60 and falling back after each pass.
- No new `concord_inbox_reconcile_errors_total` for 30 minutes.
- The affected mailbox receives a test message and logs in over IMAP.
