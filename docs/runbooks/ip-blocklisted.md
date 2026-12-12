# Runbook: Egress IP or Domain Blocklisted

**Severity:** P1 · **Alert:** `concord_ip_dnsbl_listed == 1`, `concord_dnsbl_quarantines_total` increases, or the `dnsbl` step of `deliverability.yml` fails · **Also:** `concord_dnsbl_checks_total{status="error"}` rising (lookups failing, see Diagnosis 1)

How the watchdog works: [DELIVERABILITY.md §4.9](../DELIVERABILITY.md#49-dns-blocklist-watchdog).

## Symptoms

- The alert names the IP and the list (`ip`, `rbl` labels). The core logs `egress ip listed on a dns blocklist` and `egress ip quarantined` with IP, list and pool.
- Rising `5.7.1` / `550` rejections that mention a blocklist; `concord_isp_deferral_ratio` up for the affected pool.
- `concord-core egress list` shows the IP as `quarantined`.

## Impact

Mail from the listed IP is rejected or sent to spam by receivers that use the list. Once quarantined, the IP carries no new mail; the other IPs of the pool carry its share within their warmup caps, so warming pools may queue mail (`RATE_LIMITED` until the next UTC day). A listed **platform domain** affects all pools and is more serious.

## Immediate mitigation

1. Confirm the automatic quarantine: `concord-core egress list` (run with the core's environment) shows the IP `quarantined`. If not (the watchdog is off or its lookups fail), run one pass now: `concord-core egress blocklist`. It quarantines every listed sending IP and exits 1 while anything is listed or a lookup failed.
2. Re-render and ship the KumoMTA inventory so KumoMTA stops using the IP: `concord-core egress render -file egress` (the operator job does this after each change).
3. If the pool has fewer than two healthy IPs left, expect warmup caps to bind; transactional has priority. Add a warm IP to the pool in the inventory file if the backlog grows ([ip-warmup.md](./ip-warmup.md)).
4. For a listed platform domain, pause the `mkt` and `probation` pools entirely (declare their IPs `paused` in the inventory) and page the secondary.

## Diagnosis

1. Separate listings from lookup failures. A failed lookup never quarantines. `concord_dnsbl_checks_total{status="error"}` for Spamhaus usually means a missing or wrong `CONCORD_SPAMHAUS_DQS_KEY`, or queries reaching Spamhaus's public mirror from a cloud resolver (it answers `127.255.255.x`, which counts as an error, not a listing).
2. Read the listing reason on the list's lookup page. Note the time of the triggering mail if shown.
3. Find the sender: dashboard `deliverability / by-ip` → top organizations by volume, bounce rate and complaint rate on that IP in the 24 h before the listing.
4. Check for spam-trap hits (`suppression_list` rows with `source_detail` trap, platform scope), anomaly holds and DMARC failure warnings ([dmarc-failure-spike.md](./dmarc-failure-spike.md)) in the same window.
5. If no tenant stands out, check for a compromised credential (new ASN, burst volume) and for backscatter from the bounce processor.

## Fix

1. Stop the cause: suspend the stream or organization ([tenant-abuse.md](./tenant-abuse.md)), or revoke the credential.
2. **Whole-network listings** (UCEPROTECT Level 3 and similar) cover all of Hetzner and cannot be cleared by us. They are not queried; if one was added to `CONCORD_DNSBL_ZONES`, remove it.
3. **Microsoft (Outlook.com, Hotmail) blocks** are not a public list. Submit Microsoft's sender support form for the address with the SNDS data, and tell Hetzner's abuse desk if a whole range is affected. If it is not cleared within 48 h, move the pool's Microsoft traffic to the fallback addresses at the second provider.
4. Request delisting through the list's own process. State what happened and what was fixed. Do not request delisting before the cause is stopped; repeat listings escalate.
5. When delisted, release the IP: `concord-core egress release -ip <ip>`. It checks every list again and refuses (exit 1, naming the list) while any list still lists the IP or does not answer. On success the IP is `warming` again from the stage it had reached, so the warmup raises it back gradually. Re-render the KumoMTA inventory.
6. Open an `abuse_cases` row of kind `dnsbl_listing` and link the incident.

## Verification

- `concord_ip_dnsbl_listed == 0` for the IP on all lists for 1 h; `concord-core egress blocklist` exits 0.
- `concord-core egress list` shows the IP `warming`.
- Seed-inbox test for the pool shows Inbox placement (`concordctl deliverability seed-test`; [DELIVERABILITY.md §7](../DELIVERABILITY.md#7-continuous-verification-deliverabilityyml--runtime)).
- Bounce and deferral ratios for the pool are back under threshold.
