# Runbook: Message Blob Store Failing

**Severity:** P1 (unavailable, corrupt) / P2 (configuration errors) · **Alerts:** `ConcordBlobStoreUnavailable`, `ConcordBlobObjectCorrupt`, `ConcordBlobStoreErrors`

How the store works: [OPERATIONS.md, Object storage](../OPERATIONS.md#object-storage-message-content).

## Symptoms

- `concord_blob_operation_errors_total{driver="s3",kind="unavailable"}` rising: the bucket is down or throttling.
- `kind="corrupt"`: an object failed authentication when opened.
- `kind="error"`: configuration, for example `403` from missing permissions or wrong credentials.
- `/readyz` of `concord-core` reports `"blobs":"degraded"`; sends fail with `UNAVAILABLE` (SMTP `451 4.3.0`).

## Impact

Intake cannot store new content and delivery cannot read it: sends are refused as retryable and the queue stops moving. A corrupt object cannot be delivered; if many are corrupt, a key-encryption key was lost or the bucket was tampered with, which is a security incident.

## Immediate mitigation

1. Unavailable: check SeaweedFS (or the provider's status) and the network path from the core; restore it before anything else.
2. Configuration errors right after a deploy or a credential rotation: roll back the change (both credentials work during a correct rotation).
3. Corrupt objects: do not delete or rewrite anything. Preserve evidence and follow [key-compromise.md](./key-compromise.md); check that every KEK still needed is in the keyring.

## Diagnosis

1. Split the errors by `op` (`put`, `get`, `delete`) and `kind`.
2. `concord_blob_operation_duration_seconds` for slow operations before the errors started (throttling, a full volume).
3. Core logs carry organization and message IDs only; compare the failing objects' age with the KEK rotation history.

## Fix

| Finding | Action |
| :--- | :--- |
| Store down or full | Restore or grow it through Git; the core recovers on its own |
| Credentials or permissions | Fix the Secret or the bucket policy through Git (`GetObject`, `PutObject`, `DeleteObject`, `ListBucket`) |
| KEK missing from the keyring | Re-add the old KEK; objects open again |
| Tampering | Security incident; restore the objects from the off-site bucket |

## Verification

- `concord_blob_operation_errors_total` stays flat for 15 minutes and `/readyz` no longer reports `degraded`.
- Sends are accepted and the delivery queue drains.
