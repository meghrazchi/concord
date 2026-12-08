# DNS Guide — Platform Zones, Customer Domains & Resolution

> Decisions: [ADR-016](./adr/ADR-016-dns-automation-libdns-dnscontrol-dnssec.md) · Related: [DELIVERABILITY.md](./DELIVERABILITY.md) · [ARCHITECTURE.md](../ARCHITECTURE.md)

Concord treats DNS as code. **No record is ever edited by hand** in a provider dashboard.

| Estate | Tool | Source of truth | Change path |
| :--- | :--- | :--- | :--- |
| Platform zones (`concord.example`) | **DNSControl** | `deploy/dns/dnsconfig.js` | PR → `dnscontrol preview` comment → merge → `dnscontrol push` |
| Reverse DNS (PTR) for egress IPs | **OpenTofu** (provider API) | `deploy/infra/` | PR → `tofu plan` → approved apply |
| Customer domains | Mail Core drift reconciler (`internal/core/domain.Reconciler`); `concord-dns` for provider writes | `domains` + `domain_dns_records` tables | Console/API/MCP → automated publish or guided manual |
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

## 2. Customer domain lifecycle (Mail Core reconciler and provider writes)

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
```

DKIM rotation is not a domain status: it runs beside the lifecycle on the domain's key sets ([DKIM rotation](#dkim-rotation-automatic-zero-downtime)), and the domain stays `active` throughout.

### Drift reconciler

The verification and drift loop of `concord-dns` runs **inside the Mail Core** (`internal/core/domain.Reconciler`, started with the outbox relay; [ADR-016 addendum](./adr/ADR-016-dns-automation-libdns-dnscontrol-dnssec.md#addendum-2026-12-05-the-drift-loop-runs-in-the-mail-core)). The Mail Core owns domain state (ADR-013), so the loop needs no cross-tenant RPC or service principal. Provider writes run in the core too ([Provider API](#provider-api-libdns), [ADR-016 addendum 2026-12-06](./adr/ADR-016-dns-automation-libdns-dnscontrol-dnssec.md#addendum-2026-12-06-provider-writes-run-in-the-mail-core)).

- **Claim, not leader election.** Every replica runs the loop. Each pass claims due domains through `concord_claim_domain_checks` (`FOR UPDATE SKIP LOCKED`), a `SECURITY DEFINER` function owned by `concord_platform` that can only move `next_check_at` forward. The claim is a lease (2 min) written to `next_check_at`. The check result is committed only while that lease still holds (the lease is the fencing token), so a replica that stalls past its lease commits nothing.
- **Schedule.** A domain is due when `next_check_at` is empty or past. After a check:

  | Result | Next check | `check_failures` |
  | :--- | :--- | :--- |
  | Every required record verified (domain is or becomes `active`) | `+6h` | reset to 0 |
  | Anything else (pending, degraded, or a temporary lookup error) | `+1m`, doubling per consecutive failure, at most `+1h` | +1 |

  Pending domains are polled for 7 days after they are added. After that only an on-demand `domains.verify_dns` checks them. Paused and suspended domains are never polled. Every value is configurable (`CONCORD_DNS_RECONCILE_*`, [DEVELOPMENT.md §3](./DEVELOPMENT.md)).
- **Transitions** use the same rules as an on-demand verification: `pending → active` and `degraded_dns → active` when every required record verifies, and `active → degraded_dns` when a required record is missing or wrong. Temporary lookup errors never degrade a domain. Every transition is audited (`domain.status.<new status>`, actor `system` for the loop) and reported in its transaction to the `ports.DomainEvents` hook, which the webhook adapter turns into `domain.verified` and `domain.dns_degraded`.
- **Sending from a degraded domain** ([DELIVERABILITY.md §2](./DELIVERABILITY.md#2-outbound-pre-send-policy-gates-blocking), gate 2) is refused while its last check found a DKIM or return-path record missing or wrong, and allowed with a `domain_dns_degraded` warning when only another record (SPF include, DMARC, ownership) fails or a lookup failed temporarily (`error`), so a resolver outage on our side never turns into a permanent `550`.
- **Metrics** (no domain names or IDs as labels): `concord_domain_dns_checks_total{trigger,outcome}`, `concord_domain_dns_record_failures_total{purpose,status}`, `concord_domain_status_transitions_total{from,to,trigger}`, `concord_domain_dns_check_duration_seconds{trigger}`, `concord_domain_reconcile_errors_total{stage}`, and `concord_policy_warnings_total{warning}`.

Not yet built: the `degraded_dns → paused` step after 72 h, the `concord_domain_dns_status{status}` gauge, authoritative-only queries (the loop uses the configured resolver), and provider auto-repair.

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

1. **Provider API (libdns):** the customer connects the provider that hosts the zone with a zone-scoped token, and Concord publishes the plan there. See [Provider API](#provider-api-libdns) below.
2. **Domain Connect** (not built yet): for supporting registrars, a signed template is applied after the customer gives consent.
3. **Manual:** the console, API, and the `domains.get_dns_plan` MCP tool return the exact records. `domains.verify_dns` explains each mismatch in plain language.

### Provider API (libdns)

Built in the Mail Core (`internal/core/dnsprovider`, drivers in `internal/core/dnszone`): `DNSProviderService` over ConnectRPC, the REST endpoints in [API.md](./API.md#dns-provider-connections) and the `domains.apply_dns` MCP tool.

- **Providers.** `cloudflare` (an API token with Zone → DNS → Edit on the one zone) and `hetzner` (a Hetzner Cloud API token of the project that holds the zone, read and write). `CONCORD_DNS_PROVIDERS` selects them; `memory` is an in-process provider for development and tests. `GET /v1/dns-providers` lists the enabled providers and the credential fields each needs.
- **Connect.** `POST /v1/domains/{id}/dns-connection` with `{"provider", "zone"?, "credentials"}`. The zone defaults to the registrable domain (`acme.com` for `mail.acme.com`) and must be the domain or a parent. Concord reads the zone once to prove the token works, then seals the credentials with the key manager (bound to the organization, connection and provider) and stores them in `dns_provider_connections` (one connection per domain, row-level security like every tenant table). Credentials are **write-only**: never returned, logged, or put in errors. Needs `CONCORD_KEYS_DRIVER`.
- **Apply.** `POST /v1/domains/{id}/dns-connection/apply` (`{"dry_run": true}` to preview) reads the zone, computes one change per plan record and, unless it is a dry run, deletes the stale records Concord owns and appends the missing ones, then verifies the domain. Running it again changes nothing.

  | Record | What apply does |
  | :--- | :--- |
  | Ownership, DKIM, return path | Create when missing; replace only Concord's own stale value (a `concord-verify=` token, a DKIM key record at Concord's selector, a return-path CNAME). Other records at those names are kept. A TXT name that holds a CNAME, or a return-path name that holds other records, is a `conflict`. |
  | SPF | Merge `include:<platform>` into the existing record before its `all`/`redirect` (other terms untouched), or create one. `conflict` when there are several SPF records, the record is invalid or `+all`, or the merged record would need more than 10 lookups (or the lookups cannot be counted now). |
  | DMARC | Create when missing; an existing valid record is kept (it may be stricter than Concord's `p=none`); several or invalid records are a `conflict`. |
  | MX, MTA-STS, TLS-RPT | `skip`: they change how the customer receives mail and are never written automatically. |

  Conflicts are reported with a plain-language `detail` and never forced. Writes are per record, one record set (name and type) at a time: exact-match delete first, then append, and the zone is read back after each step because providers write one record per API call and some report deletes they did not make. A set that did not change as asked is undone (records it added are removed, records it deleted are put back) and the apply fails with `change_incomplete`; if the undo fails too, it fails with `partially_applied` and names the record set to check. An SPF record is never added at a name that already holds one. Applies of one domain are serialized across replicas by a per-domain lease (`dns_apply_leases`); a second apply while one runs is refused with 503 and `retry_after` (dry runs write nothing and take no lease).
- **Failures** carry a stable code, never provider text: `auth_failed`, `zone_not_found`, `change_rejected`, `partially_applied` (400), `rate_limited` (429), `timeout`, `provider_unavailable`, `change_incomplete` (503), as the problem's `dns_provider_error`. The connection records the last code (`status: failing`) until a later call succeeds.
- **Egress.** The core calls the providers' HTTPS APIs at the fixed endpoints of the drivers; the read and writes of one request share `CONCORD_DNS_PROVIDER_TIMEOUT` (default 20 s, at most 25 s).

Not built yet: Domain Connect, CNAME-delegated DKIM, provider auto-repair from the drift loop, and Route 53, Google Cloud DNS, Azure and DigitalOcean.

### Verification rules

- Query the **authoritative nameservers directly** (resolve NS, then query each with `RD=0`). Never trust caches, and require consistency across all NS.
- SPF: parse, recursively count lookups (`include`, `a`, `mx`, `ptr`, `exists`, `redirect`) to ≤ 10, and detect duplicate SPF records and `+all`.
- DKIM: fetch through the CNAME, parse `p=`, confirm the key matches the active keypair, and verify a signed test message.
- DMARC: parse the policy and alignment, confirm the `rua` authorization record exists for external report destinations (RFC 7489 §7.1).
- MTA-STS: HTTPS fetch with a valid certificate, `mode`/`mx` patterns match the MX set, and the `id` changes when the policy changes.
- FCrDNS for every egress IP: PTR → A must equal the IP, and the PTR must equal the KumoMTA EHLO name (checked every 30 min by `deliverability.yml`).

### DKIM rotation (automatic, zero downtime)

Built in the Mail Core (`internal/core/domain.Rotator`, started with the other loops of `concord-core`). Each domain signs with one **key set** at a time: an RSA-2048 key at selector `<base>` and an Ed25519 key at `<base>e`. A key set moves through four states:

```mermaid
stateDiagram-v2
    [*] --> pending: rotation starts (90 days or RotateDKIM)
    pending --> active: published, seen twice 2×TTL apart
    active --> retired: the next set becomes active
    retired --> erased: 7 days later
```

1. **Start.** When an `active` domain's newest active set has signed for `CONCORD_DKIM_ROTATION_AFTER` (90 days), or when a customer calls `RotateDKIM` (REST `POST /v1/domains/{id}/dkim/rotate`, MCP `domains.rotate_dkim`, confirmation required), the rotator generates a new RSA-2048 + Ed25519 pair and seals both private keys with the key manager (bound to the organization, domain, selector and algorithm). The new selector is `c<yyyymmdd>` (UTC date of the start), with `-2`, `-3`, … when a selector of that day already exists. A domain has at most one pending set: a database unique index enforces it, and a second `RotateDKIM` fails with `409 ALREADY_EXISTS`. Manual rotation is accepted for `active`, `degraded_dns` and `paused` domains and refused (`422 DOMAIN_NOT_VERIFIED`) for `pending` and `suspended` ones; the automatic schedule only starts rotations for `active` domains.
2. **Publish.** The DNS plan lists the pending keys next to the active ones (not `required`, so they never degrade the domain). With a DNS provider connection the rotator applies the plan through the same path as `POST …/dns-connection/apply` (per-domain lease, exact-match writes, audited with the system as the actor). Without one the customer publishes the new TXT records; `GET /v1/domains/{id}/dns-plan`, the `RotateDKIM` answer and `domains.get_dns_plan` show them.
3. **Switch.** Each pass looks the pending records up through the configured resolver. The first lookup that finds every pending record records `pending_verified_at`; a lookup at least 2× the plan TTL later that still finds them switches signing, in one transaction: the old set becomes `retired` (`retired_at`), the new set `active` (`activated_at`). A lookup that no longer finds them clears `pending_verified_at` and starts the wait again. The signer only ever uses active keys, so no message is signed with a key receivers cannot find. A pending set that is never published stays pending; the old set keeps signing.
4. **Retire and erase.** Retired keys stay in the plan for `CONCORD_DKIM_ROTATION_RETIRE_AFTER` (7 days) so that deferred and in-flight messages still verify. Then the rotator erases them: the sealed private keys are cleared (`erased_at` set, the column set to NULL) and the records leave the plan. The next apply through a provider connection deletes exactly the erased keys' TXT records (same name, same `k=` and `p=`); other records at those names, and names the plan still publishes, are never touched. Without a connection the customer may remove them.

Every step is audited in the domain's transaction (`domain.dkim_rotation.start`, `domain.dkim_rotation.switch`, `domain.dkim_rotation.retire`; actor `system` for the rotator, the caller for `RotateDKIM`). Every replica runs the rotator: a pass scans the due domains across organizations through `concord_dkim_rotation_due` (a read-only `SECURITY DEFINER` function owned by `concord_platform`, which may read key metadata but never a key), and each step locks the domain row and re-reads the keys in a tenant transaction, so replicas never start two rotations or switch twice. `CONCORD_DKIM_ROTATION=false` stops the loop in that process, and `RotateDKIM` then answers `503`.

- **Metrics** (no domain names or IDs as labels): `concord_dkim_rotations_total{step}` (`started`, `switched`, `retired`), `concord_dkim_rotation_failures_total{step}` (`list`, `load`, `started`, `publish`, `check`, `switched`, `retired`), and `concord_dkim_rotation_duration_seconds`, the duration of one pass.
- **Key compromise.** `RotateDKIM` starts an immediate rotation; see [OPERATIONS.md](./OPERATIONS.md) for the runbook.

Not built yet: CNAME-delegated DKIM (`<selector>._domainkey.<domain>` CNAMEs to Concord's zone, so a rotation needs no customer change), a signed test message before the switch, a webhook event for rotation steps, and an emergency mode that withdraws a compromised key before its 7 days.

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
| Mail Core runtime | 6 h drift loop for customer domains (`internal/core/domain.Reconciler`, through the configured validating recursive resolver). Metrics: `concord_domain_dns_checks_total{trigger,outcome}`, `concord_domain_dns_record_failures_total{purpose,status}`, `concord_domain_status_transitions_total{from,to,trigger}`, `concord_domain_dns_check_duration_seconds{trigger}`, `concord_domain_reconcile_errors_total{stage}`. Planned: `email.domain.dns_degraded` webhooks and the `concord_domain_dns_status{status}` gauge |

Provider integrations are tested with a shared **libdns contract test suite** run against a local PowerDNS container in CI, plus a nightly job against real sandbox zones for Cloudflare and Route 53.
