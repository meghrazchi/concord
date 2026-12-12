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

## Addendum (2026-12-06): provider writes run in the Mail Core

**Decision.** Customer DNS provider connections and their writes (libdns: Cloudflare and Hetzner first) run in the Mail Core (`internal/core/dnsprovider` over the `ports.DNSProviders` port, drivers in `internal/core/dnszone`), not in `concord-dns`. This supersedes the line of the 2026-12-05 addendum that kept provider writes in `concord-dns`. Domain Connect and DKIM rotation are not built yet; where they run will be decided when they are.

**Why.**

- **Credentials stay in one place.** Provider tokens are tenant secrets. Sealing and opening them in the core (the only holder of the key manager and of tenant state, ADR-013) means no service RPC ever returns a decrypted token, and no new cross-tenant service principal is needed. A `concord-dns` executor would need exactly such an RPC.
- **Synchronous answers.** Connecting checks the token with one read call and an apply returns its per-record result (created, updated, unchanged, conflict, skipped) in the same request, including dry runs. Through `concord-dns` this would be a second hop, or an asynchronous job the API and the MCP tool would have to poll.
- **The diff needs core state.** The plan, the owned record values (ownership token, DKIM keys), the SPF lookup count and the verification that follows an apply all live in the core already (`domain.Service.Diff`, `Verify`).
- **Precedent and bounded egress.** The core already makes outbound calls (webhook delivery, the drift loop's DNS lookups). Provider calls go only to the fixed HTTPS endpoints compiled into the drivers; no tenant input chooses a host, so there is no SSRF surface. Every call has a deadline (`CONCORD_DNS_PROVIDER_TIMEOUT`, at most 25 s for the read and writes of one request together).

**Safety rules.** An apply never deletes a record the plan does not own (stale `concord-verify=` tokens, DKIM key records at Concord's selectors, a return-path CNAME pointing elsewhere, and the single SPF record it replaces with its merge). SPF is merged and refused (`conflict`) when there are several SPF records, the record is invalid or `+all`, or the merge would exceed 10 lookups. An existing valid DMARC record is kept. MX, MTA-STS and TLS-RPT records are never written. Writes are per record (exact-match delete, then append) rather than whole-set replacement, because libdns providers disagree on set semantics; when an append fails the deleted records are put back.

**Consequences.** The core needs HTTPS egress to the enabled providers' APIs (network policy). The port keeps the executor replaceable: a future `concord-dns` driver can implement `ports.DNSProviders` without changing the use case. Route 53, Google Cloud DNS, Azure and DigitalOcean are left out for now (Route 53's SDK falls back to ambient AWS credentials, which must never be used for a tenant). See the 2026-12-12 addendum for what was added.

## Addendum (2026-12-08): DKIM rotation runs in the Mail Core

**Decision.** Automatic DKIM rotation runs as a background job of the Mail Core (`internal/core/domain.Rotator`), next to the drift loop, and publishes through the provider writes of the 2026-12-06 addendum. Keys move through `pending → active → retired → erased`; the plan publishes pending and retired keys without requiring them, signing switches only after two lookups at least 2× TTL apart found the pending records, and retired keys are erased 7 days later. This settles the open question of the 2026-12-06 addendum for DKIM rotation; Domain Connect stays open.

**Why.** The keys are sealed with the key manager and opened only in the core (THREAT_MODEL T3), the key state and the domain lock live there, and the switch must happen in the same transaction that the signer reads. A rotator elsewhere would need an RPC that generates, lists and switches keys across tenants, which is a new trust boundary for no gain. Replicas share the work like the drift loop: a read-only `SECURITY DEFINER` scan owned by `concord_platform` (key metadata only, never key material) finds due domains, and each step re-reads the keys under the domain's row lock in a tenant transaction.

**Consequences.** Rotation publishes TXT records in the customer's zone: with a provider connection the core writes them; without one the customer must publish each new set every 90 days, and an unpublished set simply stays pending while the old keys keep signing. CNAME delegation (`<selector>._domainkey.<domain>` pointing into Concord's zone) would remove that step and remains planned. Withdrawing an erased key deletes only the TXT record that carries exactly that key. Details are in [DNS.md §2](../DNS.md#dkim-rotation-automatic-zero-downtime).

## Addendum (2026-12-12): the authoritative verifier is a Resolver driver

**Decision.** The "queries the domain's authoritative servers directly with `miekg/dns`" part of continuous verification is a `ports.Resolver` driver (`internal/core/resolver/authoritative`) that wraps the recursive resolver, selected by `CONCORD_DNS_VERIFY_MODE=authoritative|recursive`, not code in the domain package. It finds the zone cut and the nameservers through the recursive resolver (Unbound), queries every nameserver with `RD=0` and EDNS0, and compares. Disagreement is `model.InconsistentError`, which the domain reports as a `mismatch` with a fix that names the servers; all servers failing is `ErrUnavailable`, so a resolver or network problem never degrades a domain. It stays in the Mail Core with the drift loop (addendum 2026-12-05), not in `concord-dns`.

**Why a driver.** The domain code needs the same four lookups either way, so the port is unchanged and the choice is configuration (the architecture rules: any driver replaceable). Only the driver imports `miekg/dns`.

**Deviation.** The ADR says "no cache"; discovery of the zone cut and of the nameservers' addresses still uses the recursive resolver, which is cached and validating. Only the answers about the customer's records skip caches. DNSSEC is validated on discovery, not on the authoritative answers.

**Consequences.** The core needs DNS (UDP and TCP 53) egress to public addresses, and is the first component that connects to addresses a customer influences, so the driver refuses non-public addresses (`internal/platform/netguard`) and bounds queries, CNAME hops, nameservers and response sizes ([DNS.md](../DNS.md#authoritative-verification-as-built), THREAT_MODEL T12). Compose and dev have no public DNS and stay on `recursive`.

## Addendum (2026-12-12): Route 53, DigitalOcean and Azure drivers

**Decision.** `route53` (`github.com/libdns/route53` v1.6.3), `digitalocean` (`github.com/libdns/digitalocean`, a pseudo-version of June 2025; the module has no tags) and `azure` (`github.com/libdns/azure` v0.6.0) are drivers behind `ports.DNSProviders`, selected by `CONCORD_DNS_PROVIDERS` like Cloudflare and Hetzner. All three are MIT-licensed and build on libdns v1.1.1 or older, so the libdns version of the repository is unchanged. They are opt-in: the default stays `cloudflare,hetzner`.

**What makes them safe for tenant credentials.** Every driver requires all credential fields, so a module's fallback to the default AWS chain or to a managed or workload identity is never reached. The Route 53 driver loads the AWS SDK configuration once before building the module, because the module ends the process with `log.Fatalf` when that fails; a broken environment is now the error of one connection. The Azure driver builds the client-secret credential first, which validates the tenant and client IDs offline. The DigitalOcean module deletes by record ID, so the driver looks the IDs up first, and it drops priority, weight and port, so MX and SRV are not written. The Azure module writes one string per TXT value, so a value over 255 characters is refused before anything is sent. A `Factory` declares such limits (`UnwritableTypes`, `MaxTXTValueLength`) and the contract suite (`porttest.RunDNSZoneClientSuiteWithLimits`) checks they are refused.

**Google Cloud DNS is not added.** `libdns/googleclouddns` v1.2.0 accepts its service account key only as a file path, falls back to Application Default Credentials, and lists zones without the caller's context. Supporting it would put a customer's key on disk or use the core's identity. It will be added when the module accepts the key as content; no fork.

**Consequences.** Each new provider needs its API hosts in the core's egress policy ([DNS.md](../DNS.md#provider-api-libdns) lists them). The provider modules cannot be pointed at a fake API, so their tests run the adapter over a fake libdns provider with the real factory's configuration, plus error-classification and credential-validation tests; a nightly job against sandbox zones remains the check of the modules themselves.
