# Runbook: One-Click Unsubscribe Failing

**Severity:** P2 · **Alert:** `ConcordUnsubscribeFailing`

The one-click endpoint (RFC 8058) is served by the API edge: [OPERATIONS.md, Edge](../OPERATIONS.md#edge-one-click-unsubscribe-and-mta-sts).

## Symptoms

- `concord_unsubscribe_requests_total{operation="unsubscribe",outcome="error"}` rising.
- Recipients report that unsubscribe links do not work; complaints rise for marketing mail.

## Impact

Mailbox providers require working one-click unsubscribe from bulk senders. Failures turn into spam complaints, which trip tenants' breakers and hurt shared IP reputation. An unsubscribe that was not recorded is a compliance problem ([COMPLIANCE.md](../COMPLIANCE.md)).

## Immediate mitigation

1. Check the core and the database ([core-degraded.md](./core-degraded.md), [postgres-failover.md](./postgres-failover.md)); the request records a suppression in a tenant transaction.
2. If a deploy touched the edge or the token codec in the last hour, roll it back.

## Diagnosis

1. Compare `error` with `recorded` and `already`: all failing, or a part?
2. `unknown` rising instead of `error` means tokens no longer verify: a removed unsubscribe secret, not a storage failure.
3. Follow a failed request's trace from the edge into the core.

## Fix

| Finding | Action |
| :--- | :--- |
| Storage failure | Restore the database; recipients' clients retry the POST |
| Token keyring changed | Restore the previous secret as verifying |
| Code regression | Roll back, then fix forward with a test |

## Verification

- `outcome="error"` stays flat for 30 minutes and `recorded` resumes.
