# Runbook: Egress IP or Domain Blocklisted

**Severity:** P1 · **Alert:** `concord_ip_dnsbl_listed > 0`, or the `dnsbl` job in `deliverability.yml` fails

## Symptoms

- The alert names the IP (or domain) and the list.
- Rising `5.7.1` / `550` rejections that mention a blocklist; `concord_isp_deferral_ratio` up for the affected pool.

## Impact

Mail from the listed IP is rejected or sent to spam by receivers that use the list. Other IPs in the pool are unaffected. A listed **platform domain** affects all pools and is more serious.

## Immediate mitigation

1. Confirm the automatic drain happened: `egress_ips.status = 'draining'` for the IP (dashboard `deliverability / pools`). If not: `concordctl ops ip drain <ip>`.
2. If the pool has fewer than two healthy IPs left, lower the pool's rate cap so the remaining IPs stay inside their warmup limits: `concordctl ops pool cap <pool> --percent 50`. Marketing queues; transactional has priority.
3. For a listed platform domain, pause the `mkt` and `probation` pools entirely and page the secondary.

## Diagnosis

1. Read the listing reason on the DNSBL's lookup page. Note the time of the triggering mail if shown.
2. Find the sender. Dashboard `deliverability / by-ip` → top organizations by volume, bounce rate, and complaint rate on that IP in the 24 h before the listing.
3. Check for spam-trap hits (`suppression_list` rows with `source_detail` trap, platform scope) and anomaly holds in the same window.
4. If no tenant stands out, check for a compromised credential (new ASN, burst volume) and for backscatter from the bounce processor.

## Fix

1. Stop the cause: suspend the stream or organization ([tenant-abuse.md](./tenant-abuse.md)), or revoke the credential.
2. **Whole-network listings** (UCEPROTECT Level 3 and similar) cover all of Hetzner and cannot be cleared by us. They do not page; close the alert if one slipped through and fix the alert rule.
3. **Microsoft (Outlook.com, Hotmail) blocks** are not a public list. Submit Microsoft's sender support form for the address with the SNDS data, and tell Hetzner's abuse desk if a whole range is affected. If it is not cleared within 48 h, move the pool's Microsoft traffic to the fallback addresses at the second provider.
4. Request delisting through the list's own process. State what happened and what was fixed. Do not request delisting before the cause is stopped; repeat listings escalate.
5. When delisted, set the IP to `warming`, not `active`: `concordctl ops ip rewarm <ip> --start-percent 25`. The warmup scheduler raises it back.
6. Open an `abuse_cases` row of kind `dnsbl_listing` and link the incident.

## Verification

- `concord_ip_dnsbl_listed == 0` for the IP on all lists for 1 h.
- Seed-inbox test for the pool shows Inbox placement.
- Bounce and deferral ratios for the pool are back under threshold.
