# Runbook: Feedback Reports Dropped

**Severity:** P3 · **Alert:** `ConcordFeedbackReportsDropped`

How report ingestion works: [DELIVERABILITY.md §4.8](../DELIVERABILITY.md#48-dmarc-and-tls-rpt-reports).

## Symptoms

- `concord_feedback_reports_total{outcome="dropped"}` rising; core log `feedback report dropped`.
- Customers see no new DMARC or TLS-RPT data in the console.

## Impact

Reports are lost for the affected domains: the DMARC failure warnings and the deliverability views lack data. Sending is unaffected.

## Immediate mitigation

1. If `CONCORD_REPORT_TOKEN_SECRETS` was rotated recently, restore the removed secret as a verifying (not signing) entry: report addresses published in customers' DNS still use it.
2. If the drops come from one reporter or a burst of fabricated reports, nothing to do: dropping is the defence.

## Diagnosis

1. Split by `kind` (DMARC or TLS-RPT). All kinds at once after a deploy or secret change points at the keyring.
2. Many reports for one domain: the per-domain daily quota (`CONCORD_FEEDBACK_DAILY_QUOTA`) is dropping a flood.
3. Unknown domains or forged tokens: probing; check the source in the inbound logs.

## Fix

| Finding | Action |
| :--- | :--- |
| Secret removed too early | Re-add it to the keyring through Git; remove it only after customers' records use the new token |
| Quota flood | Leave it; raise the quota only for a verified legitimate reporter |
| Probing | No action beyond monitoring |

## Verification

- `outcome="stored"` rises again and `dropped` returns to its usual low rate.
