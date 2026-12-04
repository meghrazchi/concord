# DNS Guide — Platform Zones, Customer Domains & Resolution

> Decisions: [ADR-016](./adr/ADR-016-dns-automation-libdns-dnscontrol-dnssec.md) · Related: [DELIVERABILITY.md](./DELIVERABILITY.md) · [ARCHITECTURE.md](../ARCHITECTURE.md)

Concord treats DNS as code. **No record is ever edited by hand** in a provider dashboard.

| Estate | Tool | Source of truth | Change path |
| :--- | :--- | :--- | :--- |
| Platform zones (`concord.example`) | **DNSControl** | `deploy/dns/dnsconfig.js` | PR → `dnscontrol preview` comment → merge → `dnscontrol push` |
| Reverse DNS (PTR) for egress IPs | **OpenTofu** (provider API) | `deploy/infra/` | PR → `tofu plan` → approved apply |
| Customer domains | **`concord-dns`** reconciler | `domains` + `domain_dns_records` tables | Console/API/MCP → automated publish or guided manual |
| Recursive resolution | **Unbound** DaemonSet | `deploy/charts/unbound` | GitOps |

---

## 1. Platform zone layout

```text
concord.example.
├── mx1 / mx2                A/AAAA   → Stalwart MX nodes (DNS-only, not proxied)
├── smtp                     A/AAAA   → concord-smtp L4 LB
├── imap / pop               A/AAAA   → Stalwart
├── mta-tx-1 … mta-mkt-N     A/AAAA   → KumoMTA egress IPs (PTR ↔ A ↔ EHLO match)
├── api / app / mcp / unsub / track / autoconfig → proxied (WAF)
├── mx-dr                    A/AAAA   → secondary MX in the DR region (store-and-forward, priority 50)
├── _spf                     TXT      "v=spf1 ip4:<tx pool> ip4:<mkt pool> ip4:<probation pool> -all"
├── _dk  (subzone)           TXT      DKIM public keys for CNAME-delegated customer selectors
├── _dmarc                   TXT      "v=DMARC1; p=reject; rua=mailto:dmarc@concord.example; adkim=s; aspf=s"
├── _mta-sts                 TXT      "v=STSv1; id=<policy-hash>"
├── mta-sts                  A        → policy host (serves /.well-known/mta-sts.txt, mode: enforce)
├── _smtp._tls               TXT      "v=TLSRPTv1; rua=mailto:tlsrpt@concord.example"
├── _25._tcp.mx1 / mx2       TLSA     3 1 1 <spki-sha256>  (DANE; zone DNSSEC-signed)
├── default._bimi            TXT      "v=BIMI1; l=https://…/logo.svg; a=…"
└── bounces                  MX       → VERP return-path processing
```

DNSSEC is enabled at the provider, and DS records at the registrar are managed by the same PR flow. TLSA records are regenerated automatically by a cert-manager hook *before* certificate key rollover (publish the new + old TLSA, wait 2× TTL, then roll).

### `deploy/dns/dnsconfig.js` (excerpt)

```js
var REG = NewRegistrar("none");
var CF  = NewDnsProvider("cloudflare");

D("concord.example", REG, DnsProvider(CF), DefaultTTL(300),
  A("mx1", "203.0.113.10", CF_PROXY_OFF),
  A("mx2", "198.51.100.10", CF_PROXY_OFF),
  MX("@", 10, "mx1"), MX("@", 20, "mx2"),
  TXT("_spf", "v=spf1 ip4:203.0.113.32/28 ip4:198.51.100.32/28 -all"),
  TXT("_dmarc", "v=DMARC1; p=reject; rua=mailto:dmarc@concord.example; adkim=s; aspf=s"),
  TXT("_mta-sts", "v=STSv1; id=20261204T000000"),
  TXT("_smtp._tls", "v=TLSRPTv1; rua=mailto:tlsrpt@concord.example"),
  A("api", "192.0.2.1", CF_PROXY_ON)
);
```

---

## 2. Customer domain lifecycle (`concord-dns`)

```mermaid
stateDiagram-v2
    [*] --> pending: CreateDomain
    pending --> publishing: provider connected / Domain Connect consent
    pending --> awaiting_manual: manual mode
    publishing --> verifying
    awaiting_manual --> verifying: periodic + on-demand check
    verifying --> active: all required records verified
    verifying --> awaiting_manual: mismatch (explain fix)
    active --> degraded_dns: drift detected (6h loop)
    degraded_dns --> active: auto-repair (provider mode) or customer fix
    degraded_dns --> paused: unresolved > 72h
    active --> rotating_dkim: 90-day timer
    rotating_dkim --> active
```

### Records generated per customer domain

| Purpose | Host | Type | Value (example for `acme.com`) | Required |
| :--- | :--- | :--- | :--- | :--- |
| Ownership | `_concord.acme.com` | TXT | `concord-verify=<token>` | ✔ |
| SPF | `acme.com` | TXT | merge `include:_spf.concord.example` into existing record (never two SPF records) | ✔ |
| DKIM (RSA) | `c1._domainkey.acme.com` | CNAME | `c1.acme-com._dk.concord.example` | ✔ |
| DKIM (Ed25519) | `c1e._domainkey.acme.com` | CNAME | `c1e.acme-com._dk.concord.example` | ✔ |
| Return-Path | `bounce.acme.com` | CNAME | `bounces.concord.example` (aligned SPF via custom MAIL FROM) | ✔ |
| DMARC | `_dmarc.acme.com` | TXT | `v=DMARC1; p=none; rua=mailto:dmarc+<token>@dmarc.concord.example` → graduate to `quarantine`/`reject` | ✔ |
| MX (inbox only) | `acme.com` | MX | `10 mx1.concord.example`, `20 mx2.concord.example`, `50 mx-dr.concord.example` | inbox |
| MTA-STS | `_mta-sts.acme.com` + `mta-sts.acme.com` | TXT + CNAME | `v=STSv1; id=…` / `mta-sts.concord.example` | inbox (recommended) |
| TLS-RPT | `_smtp._tls.acme.com` | TXT | `v=TLSRPTv1; rua=mailto:tlsrpt+<token>@concord.example` | recommended |
| Tracking | `links.acme.com` | CNAME | `track.concord.example` (auto ACME TLS) | optional |
| Client autoconfig | `autoconfig.acme.com`, `autodiscover.acme.com` | CNAME | `autoconfig.concord.example` (Thunderbird and Outlook set themselves up) | inbox (recommended) |
| Client discovery | `_imaps._tcp`, `_submissions._tcp`, `_jmap._tcp` | SRV | `0 1 993 imap.concord.example`, `0 1 465 smtp.concord.example`, `0 1 443 api.concord.example` (RFC 6186 / 8314 / 8620) | inbox (recommended) |
| BIMI | `default._bimi.acme.com` | TXT | `v=BIMI1; l=…; a=…` (requires DMARC enforcement) | optional |

### Write modes

1. **Provider API (libdns):** the customer pastes a zone-scoped token (Cloudflare "Zone.DNS Edit" on one zone, Route 53 IAM policy restricted to one hosted zone…). `concord-dns` computes a **diff** and only creates or updates Concord-owned records. SPF is **merged**, never overwritten, and the merged record is validated to ≤ 10 DNS lookups before writing.
2. **Domain Connect:** for supporting registrars, a signed template is applied after the customer gives consent.
3. **Manual:** the console, API, and the `domains.get_dns_plan` MCP tool return the exact records. `domains.verify_dns` explains each mismatch in plain language.

### Verification rules

- Query the **authoritative nameservers directly** (resolve NS, then query each with `RD=0`). Never trust caches, and require consistency across all NS.
- SPF: parse, recursively count lookups (`include`, `a`, `mx`, `ptr`, `exists`, `redirect`) to ≤ 10, and detect duplicate SPF records and `+all`.
- DKIM: fetch through the CNAME, parse `p=`, confirm the key matches the active keypair, and verify a signed test message.
- DMARC: parse the policy and alignment, confirm the `rua` authorization record exists for external report destinations (RFC 7489 §7.1).
- MTA-STS: HTTPS fetch with a valid certificate, `mode`/`mx` patterns match the MX set, and the `id` changes when the policy changes.
- FCrDNS for every egress IP: PTR → A must equal the IP, and the PTR must equal the KumoMTA EHLO name (checked every 30 min by `deliverability.yml`).

### DKIM rotation (automatic, zero downtime)

1. Generate a new RSA-2048 + Ed25519 keypair (selector `cN+1`) and encrypt it with a DEK wrapped by the KMS KEK.
2. Publish the public key under `cN+1.<domain>._dk.concord.example` (Concord's zone, so the customer does nothing, thanks to the CNAME delegation pattern: customer CNAMEs point at stable `c1`/`c1e` names whose *targets* are rotated by Concord).
3. Wait 2× TTL, then verify via authoritative queries and a signed test message.
4. Switch KumoMTA signing (config reload via core → worker event).
5. Keep the old key published for 7 days (in-flight and deferred messages), then remove it.

---

## 3. Resolution path (outbound & verification)

- **KumoMTA and Go services** resolve through **Unbound** (node-local DaemonSet): DNSSEC validation, `harden-dnssec-stripped`, `qname-minimisation`, `aggressive-nsec`, `prefetch`, and `use-caps-for-id`.
- **DANE:** KumoMTA enforces TLSA for destinations that publish DNSSEC-signed TLSA records. MTA-STS is honored otherwise.
- **DNSBL queries** use a dedicated resolver path (not public resolvers, which Spamhaus blocks) with a registered DQS key where required.

---

## 4. Automation & CI

| Workflow | What it does |
| :--- | :--- |
| `dns.yml` | `dnscontrol check` + `preview` on PRs (posted as a comment); `push` on merge to `main` (environment: `dns-prod`, approval required) |
| `infra.yml` | PTR records and egress IP allocation via OpenTofu |
| `deliverability.yml` | Every 30 min: audit platform auth records, FCrDNS, TLSA ↔ certificate match, MTA-STS policy and certificate expiry |
| `concord-dns` runtime | 6 h drift loop for customer domains, emits `email.domain.dns_degraded` webhooks and metrics `concord_domain_dns_status{status}` |

Provider integrations are tested with a shared **libdns contract test suite** run against a local PowerDNS container in CI, plus a nightly job against real sandbox zones for Cloudflare and Route 53.
