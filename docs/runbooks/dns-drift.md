# Runbook: DNS Drift, Mass Domain Degradation & DNSSEC/DANE Failure

**Severity:** P1 for platform records or DNSSEC; P2 for resolver or bulk customer degradation · **Alerts:** `auth-records` job in `deliverability.yml` fails, many domains move to `degraded_dns` at once, Unbound `SERVFAIL` rate up, `ConcordTLSRPTFailures` (senders report failed TLS sessions to tenant domains)

## Symptoms

- Platform SPF, DKIM, DMARC, MTA-STS, TLSA, or PTR does not match the expected value.
- Customer domains flip to `degraded_dns` in bulk within one reconcile cycle.
- Outbound deliveries fail on MX lookups.
- `ConcordDomainReleaseBlocked`: the reconciler cannot release (delete) an unverified domain past the seven-day claim window because it has mailboxes, aliases or inbound routes, which an unverified domain should not have. Find it (`concord_domain_claim_events_total{event="release_skipped"}` has no domain label by design; the core logs the organization and domain IDs of every skip), then delete the dependent resources or the domain through the customer's organization after confirming with them.

## Impact

Wrong platform records break authentication for every tenant: mail goes to spam or is rejected under DMARC. A bad TLSA or DNSSEC signature makes DANE-validating senders refuse to deliver inbound mail.

## Immediate mitigation

1. **Platform record changed by a merge:** `git revert` the change in `deploy/dns`; `dns.yml` pushes it. Check the TTL to know how long the bad value persists.
2. **Platform record changed outside Git:** run the `dns.yml` push job manually; DNSControl restores the declared state. Then find who or what changed it (provider audit log) and rotate the provider token.
3. **Bulk customer degradation:** this is almost always our verifier or resolver, not hundreds of customers. Pause status transitions: `concordctl ops dns freeze-status`. Domains keep their current status until unfrozen.
4. **Resolver failing:** restart the Unbound pods; if the upstream path is broken, KumoMTA and the verifier fall back to the secondary resolver pool.

## Diagnosis

- `concordctl deliverability audit-dns --zone <platform zone>` shows expected vs observed, queried at the authoritative servers.
- DNSSEC: `delv` or DNSViz for the zone; check DS at the registrar against the active key.
- DANE: compare the TLSA record with the SPKI hash of the certificate actually served on port 25.
- For customer domains: is the provider API failing (`dns_provider_connections.last_error`), or did the verifier's view of the authoritative servers change?
- `ConcordTLSRPTFailures`: the `result_type` names the failure (`certificate-expired`, `sts-policy-fetch-error`, `tlsa-invalid`, …). Find the domains in their TLS reports (`GET /v1/domains/{id}/tls-reports`, `deliverability.tls_summary`); many domains at once points at the platform's MX certificate, MTA-STS host or TLSA records, one domain at its own DNS.

## Fix

- TLSA mismatch after a certificate renewal: publish the TLSA for the new key, keep the old one, wait twice the TTL. The cert-manager hook is meant to do this before rollover; fix the hook.
- DNSSEC broken at the provider: if it cannot be repaired quickly, remove the DS record at the registrar (the zone becomes unsigned, DANE stops applying, mail flows). Re-sign and re-add DS afterwards.
- Unfreeze customer status transitions once the verifier is confirmed correct against three known-good domains.

## Verification

- `auth-records` job green; DNSViz clean for the platform zone.
- Seed-inbox test shows `spf=pass dkim=pass dmarc=pass`.
- Customer domain statuses stable for one full reconcile cycle.
