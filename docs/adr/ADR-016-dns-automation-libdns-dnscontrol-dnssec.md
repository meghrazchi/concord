# ADR-016: DNS Automation — `concord-dns` (libdns), DNSControl GitOps, DNSSEC & Validating Resolver

- **Status:** Accepted
- **Date:** 2026-12-04
- **Extends:** ADR-008 (which only covered Cloudflare)

## Context

Correct DNS is the foundation of deliverability. Concord has to manage two very different DNS estates:

1. **Platform zones** it owns (`concord.example`: MX hosts, `mta-*` A/AAAA, SPF include, MTA-STS, TLS-RPT, DMARC, DKIM selector targets, BIMI).
2. **Customer domains** it does not own: these need SPF, DKIM, DMARC, return-path, MX, and MTA-STS records, published either by the customer or automatically via delegated provider access.

Hand-edited DNS causes outages and deliverability failures. Outbound delivery also needs a **DNSSEC-validating resolver** for DANE/TLSA and trustworthy MX lookups.

## Decision

1. **Platform zones as code with DNSControl** (`deploy/dns/dnsconfig.js`, Go, StackExchange). Pull requests run `dnscontrol preview` (the plan is posted as a PR comment); merges to `main` run `dnscontrol push`. Every record change is reviewed and reversible via `git revert`. DNSSEC is enabled at the provider, and DS records are managed alongside.
2. **Customer domains via `concord-dns`**, a Go reconciler service:
   - **Provider-agnostic writes** through `github.com/libdns/*` (Cloudflare, Route 53, Google Cloud DNS, Azure, DigitalOcean, Hetzner, Gandi…) when a customer grants a scoped API token (stored envelope-encrypted, see ADR-011).
   - **Domain Connect** templates for supporting registrars (one-click consent flow) and **CNAME delegation** for DKIM (`s1._domainkey.customer.com CNAME s1.customer-com._dk.concord.example`), so key rotation never needs the customer again.
   - **Manual mode** shows exact copy-paste records plus live verification.
   - **Continuous verification:** queries the domain's authoritative servers directly with `miekg/dns` (no cache), counts SPF lookups (≤ 10), checks DMARC alignment, MTA-STS policy fetch and TLS, and PTR/FCrDNS for dedicated IPs. Drift is detected every 6 h, and an `email.domain.dns_degraded` webhook fires.
   - **Automated DKIM rotation** every 90 days: publish the new selector, wait 2× TTL plus verification, switch signing, and retire the old selector after 7 days.
3. **Validating resolver:** an **Unbound** DaemonSet (DNSSEC validation, aggressive NSEC, prefetch, 0x20) serves KumoMTA and all Go services. It enables DANE (RFC 7672) on outbound delivery and resists cache poisoning of MX lookups.

## Alternatives Considered

- **OctoDNS (Python):** Comparable features, but adds a Python toolchain to a Go-only repo.
- **Terraform/OpenTofu DNS resources:** Works, but per-record churn bloats state and plan diffs are hard to read for DNS reviews.
- **Cloudflare-only API client:** Simple, but locks customers into one provider.
- **ExternalDNS:** Great for Kubernetes Ingress hosts, but not designed for mail-auth record semantics or customer domains.

## Consequences

- **Positive:** Zero hand-edited DNS. Customers on any major provider get one-click setup, and drift is caught before mailbox providers notice. DANE-capable outbound delivery.
- **Negative / Mitigations:** Many providers to test, mitigated by libdns's shared interface plus a provider contract test suite run against the PowerDNS/`libdns` mock in CI. Customer tokens are high-value secrets; they are envelope-encrypted, scoped to a single zone where the provider allows it, and can be revoked from the console.

## Addendum (2026-12-05): the drift loop runs in the Mail Core

**Decision.** Continuous verification and the 6 h drift loop run as a background job of the Mail Core (`internal/core/domain.Reconciler`), not in `concord-dns`. `concord-dns` keeps the provider writes (libdns, Domain Connect) and DKIM rotation when they are built.

**Why.** ADR-013 makes the Mail Core the only owner of tenant state, and domain status is tenant state that the send policy reads. A loop in `concord-dns` would need a cross-tenant RPC and a new system principal only to call code the core already runs for `VerifyDomain`. In the core, the loop reuses the same checker and transition rules, writes the status and its audit event in one transaction, and needs no new trust boundary.

**How replicas share the work.** No leader election: each replica claims due domains through a `SECURITY DEFINER` function owned by `concord_platform` (`FOR UPDATE SKIP LOCKED`, like the outbox claim), and the claim's lease fences the commit. `concord_app` keeps its tenant-only row-level security. Details are in [DNS.md §2](../DNS.md#drift-reconciler).

**Consequences.** DNS lookups now run in the core's pods, which already use the validating resolver. Provider writes, when they arrive, still go through `concord-dns` and come back to the core as verification results.
