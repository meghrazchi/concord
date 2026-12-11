# Runbook: Delegated DKIM Publishing Failing

**Severity:** P2 · **Alerts:** `ConcordDelegatedDKIMPublishFailing`

How it works: [DNS.md, CNAME-delegated DKIM](../DNS.md#cname-delegated-dkim-as-built). The Mail Core writes the DKIM keys of delegated domains as TXT records below `<domain label>._dk.<platform zone>` with one credential for the platform zone (`CONCORD_DNS_DKIM_CREDENTIALS`). A rotation's failures at the customer's own provider are in [dkim-rotation.md](./dkim-rotation.md).

## Symptoms

- `concord_dkim_delegated_publish_failures_total{source}` rising. `source` is `rotation` (the rotator, before a pending key can be seen), `drift` (the DNS drift loop repairing a missing or wrong `_dk` record) or `switch` (creating a domain, switching its DKIM mode, deleting it).
- Core logs `delegated dkim keys not published at creation`, `dkim rotation could not publish the delegated keys` or `dns reconciler could not repair the delegated dkim keys`, each with a provider failure code (`auth_failed`, `zone_not_found`, `rate_limited`, `provider_unavailable`, `change_incomplete`, `partially_applied`). Logs carry organization and domain IDs, never domain names or key values.
- New delegated domains stay `pending` with their DKIM CNAME checks `missing` ("Concord's key record ... is not published yet"); rotations stay pending.

## Impact

A key that is not in the `_dk` zone cannot be found through the customers' CNAMEs. Nothing signs with it: a rotation waits (the old key keeps signing), and a new delegated domain cannot become `active`. A key that disappeared from the zone after activation makes the domain's DKIM check fail on the next drift check, which turns it `degraded_dns` and, once its last check found DKIM missing, blocks sending from it. Treat a lasting failure as urgent for domains that were already active.

## Immediate mitigation

1. Find the failure code in the core logs (the alert's `source` says which loop).
2. `auth_failed` or `zone_not_found`: the credential or `CONCORD_DNS_DKIM_PROVIDER_ZONE` is wrong. Rotate the credential in OpenBao and the `concord-core` secret, then restart the core.
3. `rate_limited`, `timeout` or `provider_unavailable`: the provider is struggling. Nothing to do but wait; the drift loop and the rotator retry on their own schedules.

## Diagnosis

1. Read the platform zone at the provider: the `_dk` names must hold one TXT per active, pending and retired key, and nothing else (DNSControl ignores the subzone, `deploy/dns/dnsconfig.js`).
2. `dig +short TXT c1.<label>._dk.<platform zone>` against the authoritative servers shows what customers' CNAMEs resolve to. The label of a domain is its name with hyphens for dots, or a hash (`DelegatedLabel`, [DNS.md](../DNS.md#cname-delegated-dkim-as-built)).
3. `partially_applied` means an undo failed: the log names the record type and the provider zone is the only place to look. Fix the record by hand at the provider, once; the next sync reads the zone and repairs the rest.
4. A provider change window can also remove records: check the provider's audit log for changes to the `_dk` names.

## Fix

| Finding | Action |
| :--- | :--- |
| Credential expired or wrong | Replace it in OpenBao (`CONCORD_DNS_DKIM_CREDENTIALS`, a JSON object of the provider's credential fields), restart the core |
| Zone moved or renamed | Set `CONCORD_DNS_DKIM_ZONE` and `CONCORD_DNS_DKIM_PROVIDER_ZONE`, restart the core; customers' CNAMEs point at the zone, so a rename needs every customer's change: avoid it |
| DNSControl deleted `_dk` records | `deploy/dns/dnsconfig.js` must keep `IGNORE("*._dk", "TXT")`; restore it and let the drift loop repair (6 h) or wait for the next rotation pass |
| Provider outage | Wait; no action |

## Verification

- `concord_dkim_delegated_publish_failures_total` stays flat for an hour; `concord_dkim_delegated_publishes_total{source="drift"}` shows the repairs.
- A pending delegated domain verifies (`POST /v1/domains/{id}/verify`) once its CNAMEs are published.
