# Runbook: Tenant Abuse

**Severity:** P1 for phishing or malware, otherwise P2 · **Trigger:** circuit breaker trip, anomaly hold, report to `abuse@`, DNSBL listing traced to a tenant

## Symptoms

- An `abuse_cases` row opened automatically (kinds: `breaker_trip`, `anomaly_hold`, `external_report`).
- `concord_domain_hard_bounce_ratio_24h > 4%` or `concord_domain_complaint_ratio_24h > 0.08%` for a domain.

## Impact

One tenant's sending harms shared IP reputation. The breaker has usually paused the stream already; other tenants are unaffected unless an IP gets listed.

## Immediate mitigation

1. Check the stream is paused (case evidence shows the breaker state). If mail is still leaving: `concordctl ops org pause <org_id> --stream marketing|all`.
2. For phishing, malware, or a compromised account: suspend the organization (`concordctl ops org suspend <org_id> --case <id>`). This revokes credentials cluster-wide in under a second and purges the tenant's queued mail from KumoMTA.
3. Do not delete anything. Evidence is preserved automatically for 24 months.

## Diagnosis

Work in the staff console. Viewing message samples needs an access grant with the case ID as the ticket reference.

1. What changed: volume vs the 7-day baseline, new recipient domains, a new credential or source IP, a list import.
2. Bounce reasons (unknown-user bounces point to a bad list; policy bounces point to content or reputation).
3. Content: template lint and Rspamd score of the samples; URL reputation.
4. Consent provenance of the affected contacts.

## Fix

| Finding | Action |
| :--- | :--- |
| False positive (for example, a legitimate one-off burst) | Resume, note the reason, consider raising the baseline |
| Bad or old list | Tenant must remove unengaged and bounced contacts and confirm consent; resume at a reduced quota for 7 days |
| Compromised credential | Rotate all of the tenant's credentials, review audit log with the tenant, resume |
| Deliberate spam, phishing, or malware | Keep suspended; close the account under the AUP; report phishing URLs to the hosting provider if relevant |

Notify the tenant with the reason and the required steps in every case. Reply to the external reporter within 1 business day.

## Verification

- Case status is `resolved` or `suspended`, with a resolution note.
- After a resume: bounce and complaint ratios stay under threshold for 24 h.
- No IP listings attributable to the tenant.
