# Runbook: Credit Ledger Consistency, Staff Audit and Expiry

**Severity:** P1 (ledger mismatch, staff entry without audit row) / P2 (checks or expiry stalled, purchases rejected) / P3 (passes failing) · **Alerts:** `ConcordCreditLedgerMismatch`, `ConcordCreditStaffEntryWithoutAudit`, `ConcordCreditCheckStalled`, `ConcordCreditExpiryStalled`, `ConcordCreditPurchaseRejected`, `ConcordCreditPassFailing`

The credit ledger (`credit_ledger`, [ADR-027 addendum](../adr/ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-credits-and-gift-credits)) is append-only: the table rejects `UPDATE`, `DELETE` and `TRUNCATE` for every role. Every entry carries `balance_after`, kept under a per-organization advisory lock. `usage` entries are the credit Stripe applied to invoices; drift between the ledger and Stripe is in the [billing payments runbook](./billing-payments.md). A periodic pass (`CONCORD_CREDITS_INTERVAL`, 1 to 5 minutes, default 5) checks that each balance equals the sum of its entries and that every staff entry has its audit row, and expires gift credits past their expiry.

## Symptoms

- `concord_credit_ledger_mismatched_organizations` above 0.
- `concord_credit_staff_entries_without_audit` above 0.
- `concord_credit_check_last_success_timestamp_seconds` older than 30 minutes, or `concord_credit_expiry_last_success_timestamp_seconds` older than an hour.
- `concord_credit_purchases_total{outcome="currency_mismatch"}` rising.
- `concord_credit_checks_total{result="error"}` rising. Log: `credit pass failed`.

## Impact

- Mismatch: an organization's shown balance differs from its entries. Nothing is changed by the check; it only reports.
- Staff entry without audit: a grant or reversal exists that the organization cannot see in its audit log. Treat it as a possible unauthorized write.
- Stalled passes: the checks and expiry do not run; expired gifts stay spendable until they do. No data is lost.
- Rejected purchase: a customer paid in a currency other than the organization's ledger currency. No credits were added.

## Immediate mitigation

1. Mismatch or missing audit row: do not write corrections by hand. Pause staff grants for the affected organization until diagnosed.
2. Rejected purchase: refund the payment in Stripe, or have staff regrant the amount in the ledger currency after verifying it.

## Diagnosis

1. Mismatch: the pass logs the count only (no organization IDs in metrics). Query `credit_ledger` ordered by `seq` for the organization and compare each `balance_after` with the running sum. A gap points to a write that bypassed the service (the owner role, or a migration).
2. Missing audit row: find staff rows with `concordctl admin credits ledger --org <id>` and compare with `concordctl admin audit`. The audit row has request ID `credit-<entry id>`. Check the core log for a failed transaction near the entry time.
3. Stalled passes: core log `credit pass failed` names the stage. A database outage stops it by design ([postgres-failover.md](./postgres-failover.md)). Confirm `CONCORD_CREDITS_INTERVAL` is not set above five minutes (the core refuses to start then).
4. Currency mismatch: compare the payment currency in Stripe with the organization's earlier ledger entries.

## Fix

1. A wrong entry is never edited. Reverse it: `concordctl admin credits reverse --reason <text> --ticket <ref> <org_id> <entry_id>`, then grant the right amount with `admin credits grant`.
2. A missing audit row or a mismatch from a bypassing write is a security incident: follow [key-compromise.md](./key-compromise.md) for the access path and record a postmortem ([postmortem-template.md](./postmortem-template.md)).
3. Stalled passes: fix the cause above; the next pass catches up (expiry is idempotent per gift).

## Verification

- `concord_credit_ledger_mismatched_organizations` and `concord_credit_staff_entries_without_audit` return to 0 after the next pass.
- The two last-success timestamps move within the interval.
- The alerts resolve.
