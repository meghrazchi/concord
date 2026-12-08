# Runbook: DMARC Failure Spike

**Severity:** P2 (P1 when many domains warn at once) · **Trigger:** `concord_feedback_dmarc_platform_failures_total` increases, `concord_reputation_breaker_transitions_total{to="warning",cause="dmarc_failures"}` increases, a `circuit_breaker.domain.warning` audit entry with cause `dmarc_failures`, or a tenant asking why receivers quarantine or reject their mail

How reports are ingested and judged: [DELIVERABILITY.md §4.8](../DELIVERABILITY.md#48-dmarc-and-tls-rpt-reports).

## Symptoms

- A DMARC aggregate report showed at least 50 messages from Concord's own egress IPs for a domain, 5% or more of them failing DMARC. The domain's breakers are in `warning` with cause `dmarc_failures` for 72 h (sending continues).
- The core logs `dmarc failures from platform ips` with organization and domain IDs and the counts.
- `GET /v1/domains/{id}/dmarc` (or the MCP tool `deliverability.dmarc_summary`) shows rows with `platform_ip: true` and a non-zero `dmarc_fail`.

## Impact

Receivers apply the domain's DMARC policy to the failing messages: with `p=quarantine` or `p=reject` they go to spam or bounce. Mail Concord signs should always align, so failures from platform IPs point at a broken DKIM or return-path record, or at a platform fault. Failures from other IPs only are the customer's other senders or spoofers and never trigger this alert.

## Immediate mitigation

1. If many domains warn at once, suspect the platform: a DKIM signing fault after a deploy, a key rotation that published the wrong key, or a return-path host change. Check [dns-drift.md](./dns-drift.md) and the last deploys first; roll back if a deploy correlates ([deploy-rollback.md](./deploy-rollback.md)).
2. For one domain, check its DNS now: `domains.verify_dns` (or `POST /v1/domains/{id}/verify`). A domain whose DKIM or return-path record is missing becomes `degraded_dns`, and the drift loop repairs it in provider mode.

## Diagnosis

1. Read the summary: `GET /v1/domains/{id}/dmarc?days=7` with a support credential for the organization. Compare `dkim_pass` and `spf_pass` of the platform IPs: DKIM failing points at the DKIM CNAMEs or the key; SPF failing alone is expected when DKIM passes (DMARC passes on either), so look at `dmarc_fail`.
2. Check the domain's records against its plan: `GET /v1/domains/{id}/dns-plan`, then `POST /v1/domains/{id}/verify` (the check results name each record and what was found). A customer who replaced the DKIM CNAMEs with their own TXT keys, or removed `bounce.<domain>`, breaks alignment.
3. Check the organization's audit log for a recent DKIM rotation of the domain; a published key that does not match the signing key fails every message.
4. A report is about the period it names, usually the previous day: compare with the time of the fix before concluding it still fails.

## Fix

1. Platform fault: fix and deploy; the warnings expire after 72 h unless new reports keep failing.
2. Customer DNS: tell the customer which record to restore (the plan names it), or reapply it in provider mode. Once the records verify, the next day's reports should show the platform IPs passing.
3. Nothing to reset: the warning never pauses sending and expires by itself. Use `concord-core reputation reset -org <id> -scope domain -stream <stream> -domain <id>` only to clear it early after the fix is confirmed.

## Verification

- The next reports for the domain show `dmarc_fail` at or near 0 for `platform_ip` rows.
- The breakers return to `closed` after the warning expires, and no new `dmarc_failures` warning appears.
- `concord_feedback_dmarc_platform_failures_total` stops growing.
