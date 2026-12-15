# Runbook: Billing Export Failing, Stalled or Drifting

**Severity:** P3 (failing, stalled) / P2 (drift) · **Alerts:** `ConcordBillingExportFailing`, `ConcordBillingExportStalled`, `ConcordBillingReconciliationDrift`

The Mail Core reports closed usage days to the billing provider ([OPERATIONS.md §6](../OPERATIONS.md#billing-export-and-reconciliation), [ADR-027](../adr/ADR-027-usage-metering-and-billing-boundary.md)). Billing is off unless `CONCORD_BILLING_DRIVER` is set, and these alerts only exist where it is.

## Symptoms

- `concord_billing_export_records_total{result="failed"}` rising. Log: `billing export record failed` with the stage (`customer`, `report`, `ledger`).
- `concord_billing_export_last_success_timestamp_seconds` older than six hours.
- `concord_billing_reconciliation_drift_ppm` above 1000 (0.1%), or `concord_billing_unexported_recipients` not falling to zero after a pass.
- `concord_billing_export_records_total{result="overexported"}`: the ledger holds more than `usage_daily` for a day. This should never happen.

## Impact

- Invoices lag. Nothing is lost: the ledger resumes exactly where it stopped, and a key the provider already has is never billed twice.
- Sending is not affected. Quotas read Valkey and the plan, not the provider.

## Immediate mitigation

1. None is needed for customers. Check that the provider (or, for the `file` driver, the volume) is reachable.
2. `report` failures with the file driver: the volume is full or read-only. Free space through a pull request that resizes it.

## Diagnosis

1. Which stage? `customer`: the provider refused the customer sync. `report`: the provider refused or timed out. `ledger`: the database refused the write (see [postgres-failover.md](./postgres-failover.md)).
2. Compare the failing days with `GET /v1/usage` of one affected organization; the exporter only reports closed days (after `CONCORD_BILLING_EXPORT_GRACE`).
3. Drift with no failures: the aggregator is behind (`ConcordUsageMeteringFailing`), so days closed with less usage than they will have. The next passes report the difference as a new revision.
4. `overexported`: never edit the ledger by hand. Compare the day's `billing_exports` rows with `usage_daily`, find the cause (a recount of `usage_daily` after a bug fix is the usual one), and write a reviewed migration or job that records a credit with the provider.

## Fix

| Finding | Action |
| :--- | :--- |
| Provider down or refusing | Wait; every pass retries the same idempotency keys. Rotate the key if it was revoked ([OPERATIONS.md §6](../OPERATIONS.md#billing-export-and-reconciliation)) |
| Ledger write failing | Restore the database; the provider already holds the key, so the repeat is a no-op |
| Aggregator behind | Fix metering first; corrections follow as revisions |
| Wrong provider credentials after a rotation | Update the secret in Git and roll the core |

## Verification

`concord_billing_export_last_success_timestamp_seconds` advances at the next pass, `concord_billing_reconciliation_drift_ppm` returns below 1000, and the alert resolves.

## Post-incident

For `overexported` or a double report found at the provider, open an issue and add the missing guard (a test or a ledger check) before closing it.
