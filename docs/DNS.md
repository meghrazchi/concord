# DNS Guide — Platform Zones, Customer Domains & Resolution

> Decisions: [ADR-016](./adr/ADR-016-dns-automation-libdns-dnscontrol-dnssec.md) · Related: [DELIVERABILITY.md](./DELIVERABILITY.md) · [ARCHITECTURE.md](../ARCHITECTURE.md)

Concord treats DNS as code. **No record is ever edited by hand** in a provider dashboard.

| Estate | Tool | Source of truth | Change path |
| :--- | :--- | :--- | :--- |
| Platform zones (`concord.example`) | **DNSControl** | `deploy/dns/dnsconfig.js` | PR → `dnscontrol preview` comment → merge → `dnscontrol push` |
| Reverse DNS (PTR) for egress IPs | **OpenTofu** (`hcloud_rdns`) | `deploy/infra/modules/mail`, from the egress inventory | PR → `tofu plan` → approved apply |
| Customer domains | Mail Core drift reconciler (`internal/core/domain.Reconciler`); `concord-dns` for provider writes | `domains` + `domain_dns_records` tables | Console/API/MCP → automated publish or guided manual |
| Recursive resolution | **Unbound** (two pods, cluster-internal Service) | `deploy/charts/unbound` | GitOps |

---

## 1. Platform zone layout

As built in [`deploy/dns/dnsconfig.js`](../deploy/dns/dnsconfig.js) (prod at the apex, staging below `staging.`):

```text
concord.example.
├── @                        MX       10 mx1, 20 mx2; TXT "v=spf1 include:spf.concord.example -all" (platform mail)
├── mx1 / mx2 / imap         A/AAAA   → mail nodes (Stalwart, hostNetwork; DNS-only)
├── smtp                     A/AAAA   → submission load balancer (465/587)
├── api / console / mcp / unsub  A/AAAA → HTTPS load balancer (proxied, WAF)
├── mta-sts                  A/AAAA   → HTTPS load balancer, DNS-only (customer mta-sts.<domain> CNAMEs and per-host certificates)
├── <name>.mail              A        → one per egress IP of the inventory (PTR = A = EHLO name)
├── spf                      TXT      "v=spf1 ip4:<every egress IP that is not retired> -all" (CONCORD_DNS_SPF_INCLUDE)
├── bounce                   MX + TXT return-path target (CONCORD_DNS_RETURN_PATH_HOST): MX mx1/mx2, "v=spf1 include:spf.concord.example -all"
├── <selector>._domainkey    TXT      DKIM keys of platform mail (platform.json "dkim")
├── _dmarc                   TXT      "v=DMARC1; p=reject; adkim=s; aspf=s; fo=1; rua=mailto:dmarc@dmarc.concord.example; ruf=mailto:dmarc@dmarc.concord.example"
├── dmarc                    MX       → mx1/mx2 (report host of every customer rua, see Report addresses)
├── *._report._dmarc.dmarc   TXT      "v=DMARC1"  (RFC 7489 §7.1: accepts reports for every customer domain)
├── _mta-sts                 TXT      "v=STSv1; id=<id of the policy the edge serves>"
├── _smtp._tls               TXT      "v=TLSRPTv1; rua=mailto:tlsrpt@dmarc.concord.example"
├── @                        CAA      issue letsencrypt.org, issuewild none, iodef
└── staging.*                the same hosts, spf.staging and the staging egress IPs
```

**Inputs.** `dnsconfig.js` types no address itself:

- `deploy/dns/platform.json`: zone, load balancer and mail node addresses (the `dns_addresses` output of `deploy/infra/envs/<env>`), DKIM keys, the MTA-STS mode and id, CAA. The committed file holds documentation addresses (RFC 5737, RFC 3849); `dns.yml` runs preview and push with the real values from the repository variable `DNS_PLATFORM_JSON` (`-v platform=<file>`), and push refuses placeholders.
- The egress inventory of each environment (`deploy/kumomta/egress-inventory.json` for prod, `deploy/infra/envs/staging/egress-inventory.json`): one A record per entry, and every IP that is not `retired` in `spf[.staging]`.

**Consistency guard.** `scripts/check-egress-dns.sh` (preflight, `make dns-check`, `dns.yml`) reads DNSControl's own output (`print-ir`) and fails unless, for every environment, `deploy/infra/envs/<env>` allocates its Floating IPs and PTRs from the same inventory, every inventory IP has exactly its A record inside the zone, every sending IP is inside the environment's SPF record (`-all`), the apex SPF includes `spf.<zone>`, and the `_mta-sts` id equals the id the edge computes for the MX hosts and mode (`internal/core/domain/mtasts.go`). The mail module's tests prove one `hcloud_rdns` per inventory hostname with the PTR equal to it.

**Code defaults.** The names match `domain.DefaultConfig`; production sets `CONCORD_DNS_SPF_INCLUDE=spf.<zone>`, `CONCORD_DNS_RETURN_PATH_HOST=bounce.<zone>`, `CONCORD_DNS_MX_HOSTS=mx1.<zone>,mx2.<zone>`, `CONCORD_DNS_DMARC_RUA=mailto:dmarc@dmarc.<zone>` and `CONCORD_DNS_TLSRPT_RUA=mailto:tlsrpt@dmarc.<zone>`. When the platform domain's MTA-STS policy switches to `enforce` (14 days after its verification), set `mta_sts_mode` and `mta_sts_id` in the platform values; the guard prints the expected id.

**DNSSEC.** Signing is switched on once at the DNS provider and the DS record is published at the registrar (bootstrap step 3). TLSA records for DANE (`_25._tcp.mx1/mx2`), BIMI for the platform's own domain and the secondary MX `mx-dr` are not published yet; each is added here when the component behind it exists. The `_dk` subzone of CNAME-delegated DKIM is written by Concord, not by DNSControl ([below](#cname-delegated-dkim-as-built)).

**Running it.** `make dns-check` runs `dnscontrol check` and the guard offline (pinned DNSControl from `scripts/hooks/tool.sh`). DNSControl reads only files below its working directory, so it always runs from the repository root with `--config deploy/dns/dnsconfig.js`. `creds.json` is never committed (`.gitignore`, gitleaks rule `dnscontrol-creds-file`, `scripts/check-sops-encrypted.sh`); `dns.yml` writes one that references `$CLOUDFLARE_API_TOKEN`, read from OpenBao.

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

  Pending domains are polled for 7 days after they are added. After that the domain is released (deleted, [Domain claiming](#domain-claiming-as-built)), unless it was verified before. Paused and suspended domains are never polled. Every value is configurable (`CONCORD_DNS_RECONCILE_*`, [DEVELOPMENT.md §3](./DEVELOPMENT.md)).
- **Transitions** use the same rules as an on-demand verification: `pending → active` and `degraded_dns → active` when every required record verifies, and `active → degraded_dns` when a required record is missing or wrong. Temporary lookup errors never degrade a domain. Every transition is audited (`domain.status.<new status>`, actor `system` for the loop) and reported in its transaction to the `ports.DomainEvents` hook, which the webhook adapter turns into `domain.verified` and `domain.dns_degraded`.
- **Sending from a degraded domain** ([DELIVERABILITY.md §2](./DELIVERABILITY.md#2-outbound-pre-send-policy-gates-blocking), gate 2) is refused while its last check found a DKIM or return-path record missing or wrong, and allowed with a `domain_dns_degraded` warning when only another record (SPF include, DMARC, ownership) fails or a lookup failed temporarily (`error`), so a resolver outage on our side never turns into a permanent `550`.
- **Metrics** (no domain names or IDs as labels): `concord_domain_dns_checks_total{trigger,outcome}`, `concord_domain_dns_record_failures_total{purpose,status}`, `concord_domain_status_transitions_total{from,to,trigger}`, `concord_domain_dns_check_duration_seconds{trigger}`, `concord_domain_reconcile_errors_total{stage}`, and `concord_policy_warnings_total{warning}`.

**Pause, resume and delete.** A customer can pause a domain (`PATCH /v1/domains/{id}`, `{"paused": true}`); the reconciler and `verify` leave a paused domain alone, and resuming sets it `pending` and verifies it again. Deleting a domain (`DELETE /v1/domains/{id}`) is refused with `DOMAIN_IN_USE` while mailboxes, aliases or inbound routes exist, revokes the API keys bound to it and removes its DKIM keys. Concord does not remove records it published in the customer's zone: with a provider connection, remove them there or delete them by hand; the next apply no longer manages them.

Not yet built: the general `degraded_dns → paused` step after 72 h (only the ownership record has it, [Domain claiming](#domain-claiming-as-built)), the `concord_domain_dns_status{status}` gauge, and provider auto-repair. Lookups go to the zone's own nameservers when `CONCORD_DNS_VERIFY_MODE=authoritative` ([Authoritative verification](#authoritative-verification-as-built)).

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
| MTA-STS | `_mta-sts.acme.com` + `mta-sts.acme.com` | TXT + CNAME | `v=STSv1; id=<policy id>` / `mta-sts.concord.example` (the edge, see [MTA-STS](#mta-sts-as-built)) | inbox (recommended) |
| TLS-RPT | `_smtp._tls.acme.com` | TXT | `v=TLSRPTv1; rua=mailto:tlsrpt+<token>@dmarc.concord.example` | recommended |
| Tracking | `links.acme.com` | CNAME | `track.concord.example` (`CONCORD_DNS_TRACKING_HOST`, see [Click and open tracking](#click-and-open-tracking-as-built)) | optional |
| Client autoconfig | `autoconfig.acme.com`, `autodiscover.acme.com` | CNAME | `autoconfig.concord.example` (Thunderbird and Outlook set themselves up, [below](#mail-client-autoconfig-as-built)) | inbox (recommended) |
| Client discovery | `_imaps._tcp`, `_pop3s._tcp`, `_submissions._tcp`, `_submission._tcp`, `_imap._tcp`, `_pop3._tcp`, `_autodiscover._tcp` | SRV | `0 1 993 imap.concord.example`, `0 1 995 pop.concord.example`, `0 1 465 smtp.concord.example`, `0 1 587 smtp.concord.example`, `0 0 0 .`, `0 0 0 .`, `0 1 443 autoconfig.concord.example` (RFC 6186 / 8314, [below](#mail-client-autoconfig-as-built)) | inbox (recommended) |
| BIMI | `default._bimi.acme.com` | TXT | `v=BIMI1; l=https://…/logo.svg; a=https://…/vmc.pem;` (only while DMARC is enforced, [below](#bimi-as-built)) | optional |

### Domain claiming (as built)

Code: `internal/core/domain` (`claims.go`, `release.go`, `ownership.go`, `disputes.go`), migrations `00043` and `00044`.

- **The name is unique, the claim is not final.** A domain name belongs to one organization at a time (`domains_name_key`). A name that is verified, meaning the domain once reached `active`, is never given to another organization by `POST /v1/domains`: that call fails with `409 DOMAIN_ALREADY_VERIFIED`. The answer is the same whichever organization has the name, and it says nothing about who that is. A paused or resumed domain stays verified.
- **An unverified claim blocks no one for long (release).** A domain that never reached `active` within seven days of being added is released. **Release means deleted**: the reconciler deletes it with the rules of `DELETE /v1/domains/{id}` (its DKIM keys, checks and keys bound to it go). An unverified domain cannot have mailboxes, aliases or inbound routes, because inbound needs an active domain; if one somehow does, the domain is skipped, counted in `concord_domain_claim_events_total{event="release_skipped"}` and the `ConcordDomainReleaseBlocked` alert fires. The same pass that polls domains runs the release (`Reconciler.Release`, oldest first, 20 per pass). The owning organization gets the `domain.released` webhook and an audit row `domain.release` with actor type `system`. Nothing the customer published in its DNS zone is touched.
- **Takeover by proof.** A second organization that adds a name another organization added but never verified gets a pending domain of its own, with its own token and DNS plan, that shows only the ownership record. It is stored as a claim (`domain_claims`, tenant-isolated, valid for seven days) and is verified on demand only (`POST /v1/domains/{id}/verify`, `domains.verify_dns`); the reconciler does not poll claims. When the claimer's ownership token verifies, the first organization's unverified domain is deleted, the claimer's domain is created under the same ID and token, and both organizations get an audit row (`domain.taken_over`, `domain.claim.takeover`) with the webhook `domain.taken_over` going to the one that lost the name. If the first organization's domain turns out to be in use, the claimer gets the generic `DOMAIN_ALREADY_VERIFIED`. A claim verifies its ownership record and nothing else, so a claim cannot send. Claims that expire are purged by the same release pass.
- **Disputes of a verified domain.** An organization that owns a name another organization has verified opens a dispute: `POST /v1/domain-disputes` (`dns:write`, key not bound to a domain; the SDK `OpenDomainDispute`, `concordctl domains dispute`, the tool `domains.dispute_open`). The call answers the same for a verified, an unverified or an unknown name and returns a fresh token with the ownership record to publish at `_concord.<name>`; at most ten disputes are open per organization. The owner never sees the dispute. Staff with the `abuse` or `admin` role work them through the `AdminService` RPCs `ListDomainDisputes`, `GetDomainDispute` and `ResolveDomainDispute` (`concordctl admin domains dispute list|show|resolve`; the Domains and disputes menu of the staff console ([ADR-026 addendum](./adr/ADR-026-platform-admin-plane-and-abuse-desk.md#addendum-2026-12-16-the-staff-consoles-menus-overrides-and-domain-disputes)) calls them too, and these staff RPCs have no MCP tool for the reason in [MCP_AND_TOOLS.md](./MCP_AND_TOOLS.md)). A reason and a ticket are required, and both organizations get a staff-actor audit row. The procedure is [OPERATIONS.md](./OPERATIONS.md#resolving-a-domain-dispute-as-built).
- **Ownership is rechecked.** The drift loop checks the ownership record of every `active` or `degraded_dns` domain. When it has been missing or wrong for 72 hours (`CONCORD_DNS_OWNERSHIP_LOSS_AFTER`; the clock is `ownership_missing_since`, cleared by one verified check and not started by a temporary lookup error), the domain is paused with `paused_reason: "ownership_lost"`, the organization gets the `domain.ownership_lost` webhook and an audit row `domain.status.paused` with actor `system`. Resuming is the existing `PATCH /v1/domains/{id}` with `paused: false`, which verifies again at once. Only the ownership record has this 72-hour step. **The general `degraded_dns → paused` step for the other records (SPF, DKIM, return path and the rest) is still not built.**
- **Subdomains.** A subdomain of a verified domain of the same organization needs no ownership token of its own: its ownership check passes with `Observed: inherited from a verified parent domain` and the domain reports `ownership_inherited: true`. The other records are still required. It follows the setting `domains.inherit_parent_ownership` ([ADR-032](./adr/ADR-032-settings-catalog-defaults-and-layered-overrides.md)), on by default, owner and admin may change it, and it is registered at **organization scope** because domain scope is not built (one value for all of the organization's domains). A subdomain with its own valid token keeps it. When the parent stops being verified (deleted, never active, paused, or suspended) or the setting is turned off, the subdomain is checked against its own token and follows the ownership step above. A failing settings read turns inheritance off, never on.
- **A CNAME for the ownership record.** `_concord.<domain> CNAME <token>.<ownership zone>` is accepted in place of the TXT (`CONCORD_DNS_OWNERSHIP_ZONE`, default `verify.concord.example`; `verify.staging.concord.example` in staging). The verifier compares only the CNAME target string. The platform zone nevertheless must answer `<token>.verify.<zone>`, or a recursive resolver that follows the CNAME gets NXDOMAIN: `deploy/dns/dnsconfig.js` publishes the wildcard `*.verify` (and `*.verify.staging`) as A and AAAA records, never as a CNAME so the resolver's canonical name keeps the token. The DNS plan still lists the TXT; the fix text of a failing ownership check names both forms.
- **Metrics:** `concord_domain_claim_events_total{event}` (released, claim_started, claim_expired, taken_over, transferred, ownership_paused, dispute_opened, dispute_transferred, dispute_rejected, release_skipped, takeover_refused), and the stages `release` and `expire` of `concord_domain_reconcile_errors_total`. No domain names or IDs are labels or log fields; logs carry `org_id` and `domain_id` only.
- **Events:** `domain.released`, `domain.taken_over` and `domain.ownership_lost` ([API.md §5](./API.md)). Reasons: `DOMAIN_ALREADY_VERIFIED` and `DISPUTE_STATE_CONFLICT` ([API.md §2](./API.md)).

### Click and open tracking (as built)

On a platform with `CONCORD_DNS_TRACKING_HOST` and `CONCORD_TRACKING_SECRETS` set, the DNS plan of every domain gains one optional CNAME, `links.<domain>` to that host (the DNS-only `track.<zone>` record in `deploy/dns`). It is never required for activation, a failing check of it never degrades the domain, and, like MX, it is never published automatically by a provider apply: it decides where the domain's links point, so the customer publishes it. A platform without those variables has no such record.

The record only matters when the customer turns tracking on (`PATCH /v1/domains/{id}`, `tracking_enabled`). That needs the CNAME to have verified and the certificate of `links.<domain>` to be installed on the edge, which staff record with `concordctl admin domain tracking-certificate` ([DELIVERABILITY.md §4.10](./DELIVERABILITY.md#410-click-and-open-tracking-opt-in), [OPERATIONS.md](./OPERATIONS.md#edge-certificates)); issuing it per customer domain is still manual (cert-manager through `edge.hosts.tracking`), and automating that is the remaining precondition. Turn tracking off before removing the CNAME: links in mail already sent stop working without it.

### BIMI (as built)

BIMI shows the brand's logo next to mail from the domain in the inboxes that support it. A customer sets, per domain, a logo URL (`bimi_logo_url`, an SVG Tiny PS file over HTTPS) and optionally the URL of the VMC or CMC certificate that proves the mark (`bimi_certificate_url`), with `PATCH /v1/domains/{id}`, the MCP tool `domains.update_settings` or `Client.SetDomainBIMI`. An empty string removes a setting, and removing the logo removes the certificate. Nothing is set by default.

**When the record is in the plan.** With a logo URL, the plan gains the optional TXT record `default._bimi.<domain>`, `v=BIMI1; l=<logo>; a=<certificate>;` (`a=` only when set), only while the domain's DMARC is enforced: exactly one DMARC record with `p=quarantine` or `p=reject` and no `pct` below 100. The core reads that from the stored result of the last verification (the `Observed` values of the `_dmarc` check), so BIMI appears in the plan at the first verification after the customer's DMARC reaches enforcement and leaves it at the first one after DMARC lapses. Otherwise the record is withheld and `GET /v1/domains/{id}/dns-plan` answers with `bimi_notice` (the MCP tool `domains.get_dns_plan` too), which names the reason: DMARC not yet verified, `p=none`, `pct` below 100, or more than one DMARC record. The suggested DMARC record of the plan stays `p=none`; graduating it is the customer's decision ([DELIVERABILITY.md §1](./DELIVERABILITY.md#1-mailbox-provider-requirements-enforced-by-construction)).

**Validation, no network.** Both URLs must be `https` URLs of at most 1024 printable ASCII characters, without quotes, semicolons, backslashes, spaces, user information, port or fragment, whose host is a public name: a domain below a public suffix, not an IP address, `localhost` or a private top-level domain such as `.local` or `.internal` (`domain.ValidateBIMIURL`). A URL that breaks a rule is refused with `400 INVALID_ARGUMENT` naming the field, not its value. The core never fetches the logo or the certificate, so a customer URL gives no way to make Concord connect anywhere (T12 in [THREAT_MODEL.md](./THREAT_MODEL.md)); checking that the logo really is SVG Tiny PS, and the certificate against the domain, is a later step. The mail clients fetch the files themselves.

**Optional, never published for the customer.** The record is never required for activation, a failing check never degrades the domain, and, like MX and tracking, a provider apply reports it as `skip` and never writes it: it is the customer's brand statement. Drift is checked like every other record: the verification and the 6-hourly reconciler compare the published `l=` and `a=` tags with the plan (a missing `a=` equals an empty one) and report `missing` or `mismatch` with the fix. The value can exceed 255 bytes; DNS providers split a long TXT value into strings that resolvers join, which the verifier does too.

### Mail-client autoconfig (as built)

For a domain with inbound mail enabled (`PATCH /v1/domains/{id}/inbound`, [INBOX.md](./INBOX.md)) the DNS plan gains two optional CNAMEs, `autoconfig.<domain>` and `autodiscover.<domain>`, both to `CONCORD_DNS_AUTOCONFIG_HOST`, and the SRV records of [SRV records](#srv-records-for-mail-clients). They are never required for activation and, like MX, are never published automatically by a provider apply. A domain without inbound mail has none of these records.

The hosts are served by the edge role of `concord-api` ([API.md §10](./API.md#10-public-edge-endpoints)), which asks the Mail Core for the domain's servers (`EdgeService.GetMailClientConfig`):

- **Thunderbird:** `GET /.well-known/autoconfig/mail/config-v1.1.xml` and `GET /mail/config-v1.1.xml` on `autoconfig.<domain>`, with the optional `emailaddress` query parameter.
- **Outlook:** `POST /autodiscover/autodiscover.xml` (POX request and response; `/Autodiscover/Autodiscover.xml` too) and the JSON v2 redirect `GET /autodiscover/autodiscover.json/v1.0/{email}?Protocol=AutodiscoverV1` on `autodiscover.<domain>`.
- **Servers named:** IMAP `CONCORD_DNS_IMAP_HOST` 993 (TLS), POP3 `CONCORD_DNS_POP3_HOST` 995 (TLS), SMTP submission `CONCORD_DNS_SMTP_HOST` 465 (TLS) and 587 (STARTTLS), password authentication with the full address as the user name. Defaults are `imap.`, `pop.` and `smtp.concord.example`, as in [INBOX.md §3](./INBOX.md#3-connecting-a-mail-client).
- **No oracle.** The answer is per domain, never per address: the address a client sends is checked only to belong to the host's domain and is otherwise ignored (Outlook's `LoginName` echoes it back, escaped). An unknown domain, one that is not verified or is suspended, and one without inbound mail all get the same `404`, as does an address of another domain.
- **Input.** The edge reads at most 4 KiB of a POST body and parses it with `encoding/xml` (no entity expansion, no external fetch); anything else than an `Autodiscover` request with an `EMailAddress` is `400`.
- **Certificates.** Each `autoconfig.<domain>` and `autodiscover.<domain>` needs a certificate, issued per host like MTA-STS ([OPERATIONS.md](./OPERATIONS.md#edge-certificates)): add both to `edge.hosts.clientConfig`.

#### SRV records for mail clients

Clients that do not use autoconfig (Apple Mail, for one) look for the servers with SRV records (RFC 6186, with implicit TLS as RFC 8314 recommends). The plan of an inbox domain carries these seven, all purpose `client_config`, optional (never required for activation), priority 0:

| Name | Weight | Port | Target |
|---|---|---|---|
| `_imaps._tcp.<domain>` | 1 | 993 | `CONCORD_DNS_IMAP_HOST` |
| `_pop3s._tcp.<domain>` | 1 | 995 | `CONCORD_DNS_POP3_HOST` |
| `_submissions._tcp.<domain>` | 1 | 465 | `CONCORD_DNS_SMTP_HOST` |
| `_submission._tcp.<domain>` | 1 | 587 | `CONCORD_DNS_SMTP_HOST` |
| `_imap._tcp.<domain>` | 0 | 0 | `.` |
| `_pop3._tcp.<domain>` | 0 | 0 | `.` |
| `_autodiscover._tcp.<domain>` | 1 | 443 | `CONCORD_DNS_AUTOCONFIG_HOST` |

- **Why `_imap` and `_pop3` point at `.`.** The platform serves IMAP and POP3 only over TLS (993 and 995); ports 143 and 110 are closed. A target of `.` is the null target of RFC 2782: RFC 6186 section 4 uses it to say that the plain-text service is not offered, so a client that asks for `_imap._tcp` learns that at once and does not fall back to an unencrypted connection. Weight and port are 0 for such a record.
- **No host, no record.** A service whose host setting is empty is left out, and so is its `.` record.
- **Value format.** In the API (`records[].value` and `priority`), in the check results and in the provider drivers an SRV value is `"<weight> <port> <target>"`, for example `1 993 imap.concord.example`, and the priority is the `priority` field, as for MX. The type is `SRV` (`DNS_RECORD_TYPE_SRV`).
- **Verification.** The record is verified when any SRV record at the name has the expected priority, weight, port and target; the target is compared without case and without the trailing dot. A record with another port or target, or a different priority or weight, is a mismatch with a fix instruction; none at all is missing. The drift loop re-checks them like every optional record: a changed or deleted SRV record updates the stored check but never degrades the domain.
- **Providers.** SRV is never written by an apply (like MX it is optional and left to the customer), but the drivers read and write it. Hetzner writes SRV records. Cloudflare reads them but refuses to write or delete one (`400`, a validation error on `record`): its API cannot match an SRV record by content, so deleting ours would delete every SRV record at that name, the customer's own included. The in-memory driver writes them.
- **Platform zone.** `deploy/dns/dnsconfig.js` publishes the same seven records for the platform's own mail domain (the apex for prod, `staging` for staging).

### Report addresses

Every customer domain gets its own DMARC and TLS-RPT report addresses, so a report can be filed under the right tenant without trusting what the report says about itself ([DELIVERABILITY.md §4.8](./DELIVERABILITY.md#48-dmarc-and-tls-rpt-reports)).

- **Address.** `dmarc+<token>@<report host>` and `tlsrpt+<token>@<report host>`, built from the mailboxes in `CONCORD_DNS_DMARC_RUA` and `CONCORD_DNS_TLSRPT_RUA` (production: `mailto:dmarc@dmarc.concord.example` and `mailto:tlsrpt@dmarc.concord.example`). Without `CONCORD_REPORT_TOKEN_SECRETS` the plan names the shared addresses and nothing is ingested.
- **Token.** 24 lower-case base32 characters: HMAC-SHA256 of the domain ID under the first secret of `CONCORD_REPORT_TOKEN_SECRETS`, label `concord/report-address/v1`, truncated to 120 bits (`internal/core/feedback/token.go`). Nothing is stored. On ingestion the core looks up each domain the report names, recomputes that domain's token and takes the report only when it matches the address it arrived at; anything else is dropped. The token is public (it is in DNS): it proves the mapping, not the content.
- **Rotation.** Put the new secret first and keep the old one after it (all secrets verify). The drift loop then reports every customer DMARC and TLS-RPT record as changed; once customers publish the new addresses (provider mode does it automatically), remove the old secret.
- **Platform zone.** The report host needs MX records to the report mailbox, and the wildcard authorization `*._report._dmarc.<report host>` TXT `v=DMARC1`, because the rua domain differs from every customer domain (RFC 7489 §7.1). Without it receivers drop the reports. `concordctl deliverability audit-dns --zone concord.example` checks both (`--report-domain` when the host is not `dmarc.<zone>`).
- **Delivery to the core.** The report mailbox passes each report with its recipient address to `FeedbackIngestService.IngestReport` (service token `CONCORD_REPORTS_TOKEN`). The Stalwart inbound hook that will do this is not built yet; until then an operator imports report files with `concordctl deliverability import-report --recipient <address> <file>`.

### Write modes

1. **Provider API (libdns):** the customer connects the provider that hosts the zone with a zone-scoped token, and Concord publishes the plan there. See [Provider API](#provider-api-libdns) below.
2. **Domain Connect** (not built yet): for supporting registrars, a signed template is applied after the customer gives consent.
3. **Manual:** the console, API, and the `domains.get_dns_plan` MCP tool return the exact records. `domains.verify_dns` explains each mismatch in plain language.

### Provider API (libdns)

Built in the Mail Core (`internal/core/dnsprovider`, drivers in `internal/core/dnszone`): `DNSProviderService` over ConnectRPC, the REST endpoints in [API.md](./API.md#dns-provider-connections) and the `domains.apply_dns` MCP tool.

- **Providers.** `cloudflare`, `hetzner`, `route53`, `digitalocean` and `azure`. `CONCORD_DNS_PROVIDERS` selects them (the default stays `cloudflare,hetzner`; the others are opt-in because each needs its API hosts in the core's egress policy); `memory` is an in-process provider for development and tests. `GET /v1/dns-providers` lists the enabled providers and the credential fields each needs. Every driver uses only the credentials of the connection: none reads environment variables, shared config files or the identity of the host. The minimum permissions the customer grants:

  | Provider | Credential fields | Minimum permissions | API hosts |
  | :--- | :--- | :--- | :--- |
  | `cloudflare` | `api_token` | API token with Zone → Zone → Read and Zone → DNS → Edit, restricted to the one zone | `api.cloudflare.com` |
  | `hetzner` | `api_token` | Hetzner Cloud project token with Read & Write (the token covers the whole project) | `api.hetzner.cloud` |
  | `route53` | `access_key_id`, `secret_access_key`, `hosted_zone_id` (optional) | An IAM user whose policy allows `route53:ListResourceRecordSets` and `route53:ChangeResourceRecordSets` on `arn:aws:route53:::hostedzone/<zone id>`. With `hosted_zone_id` set nothing else is needed. Without it the user also needs `route53:ListHostedZonesByName` (it cannot be limited to one zone), which is why the field is recommended | `route53.amazonaws.com` |
  | `digitalocean` | `api_token` | Personal access token with the custom scopes `domain:read`, `domain:create`, `domain:update`, `domain:delete`. DigitalOcean cannot limit a token to one domain, so use a team that holds only the domains Concord manages | `api.digitalocean.com` |
  | `azure` | `subscription_id`, `resource_group`, `tenant_id`, `client_id`, `client_secret` | A service principal with the built-in role **DNS Zone Contributor** assigned on the one DNS zone resource (not the subscription or the resource group), and a client secret | `login.microsoftonline.com`, `management.azure.com` |

  Limits of the provider modules, enforced by the drivers so a record is refused before anything is sent rather than half written:

  - `digitalocean`: MX and SRV records are read (without priority, weight and port, which the module drops) but never written; the module also deletes by record ID, which the driver looks up first. The other types behave as for Hetzner. Concord's apply does not write MX or SRV, so a DigitalOcean zone is fully automated except for the optional records.
  - `azure`: a TXT value longer than 255 characters is refused with `400` (a validation error on `record`), because the module writes one string per value and Azure rejects longer strings. An RSA DKIM key in `direct` mode is longer; use `dkim_mode: delegated` (CNAMEs, which fit) or publish the key by hand. A TXT value that Azure stores as several strings reads back as several records.
  - `route53`: SDK retries are limited to 3 attempts per request and the operation shares `CONCORD_DNS_PROVIDER_TIMEOUT`; TXT values are split into 255-byte strings by the module. Route 53 keeps one TTL per record set, so an append can change the TTL of the other values of that set.
  - `googleclouddns` is not offered, see the end of this section.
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

Not built yet: Domain Connect, provider auto-repair of the customer's zone from the drift loop, and Google Cloud DNS.

**Why not Google Cloud DNS (yet).** `libdns/googleclouddns` v1.2.0 (MIT, compatible with libdns v1.1.1) takes its credentials only as the *path of a key file* and otherwise falls back to the host's Application Default Credentials. Using it would mean writing a customer's service account key to disk for each call (the core runs with a read-only root file system) or letting a connection act with the core's own identity; both break the rule that a provider credential exists only in memory, opened from the sealed connection for one call. It also lists zones with `context.Background()`, so the operation timeout would not apply. The driver can be added when the module accepts the key as content (an upstream change), without touching the port. Until then a Google-hosted zone uses the manual write mode.

### Verification rules

- Query the **authoritative nameservers directly** (resolve NS, then query each with `RD=0`). Never trust caches, and require consistency across all NS ([Authoritative verification](#authoritative-verification-as-built)).
- SPF: parse, recursively count lookups (`include`, `a`, `mx`, `ptr`, `exists`, `redirect`) to ≤ 10, and detect duplicate SPF records and `+all`.
- DKIM: a delegated domain must have the CNAME, and the key is fetched through it; a direct domain must have the TXT. Parse `p=` and confirm it matches the expected key. A TXT where a CNAME is expected (or the reverse) is a mismatch with a fix hint ([CNAME-delegated DKIM](#cname-delegated-dkim-as-built)). A signed test message is not built yet.
- DMARC: parse the policy and alignment, confirm the `rua` authorization record exists for external report destinations (RFC 7489 §7.1).
- SRV (mail-client discovery): any SRV record at the name with the planned priority, weight, port and target (case and trailing dot ignored); optional, so a difference never degrades the domain.
- MTA-STS: the `_mta-sts` TXT must be `v=STSv1` with the `id` of the policy the edge serves now; a stale id is a mismatch (see [MTA-STS](#mta-sts-as-built)). Not built yet: an HTTPS fetch of the policy through the customer's CNAME.
- FCrDNS for every egress IP: PTR → A must equal the IP, and the PTR must equal the KumoMTA EHLO name (checked every 30 min by `deliverability.yml`).

### Authoritative verification (as built)

`CONCORD_DNS_VERIFY_MODE` selects where verification, the drift loop and the DKIM switch look records up:

| Mode | Where | Used by |
| :--- | :--- | :--- |
| `authoritative` | The nameservers of the record's zone, asked directly | staging and prod (`deploy/gitops/envs`) |
| `recursive` (default) | The configured resolver (Unbound), so cached answers | dev and compose, which have no public DNS to ask; `CONCORD_RESOLVER_DRIVER=static` |

The driver is `internal/core/resolver/authoritative`, a `ports.Resolver` that wraps the system resolver: the domain code does not know which one it has, and `miekg/dns` is confined to the driver. For each lookup:

1. **Zone cut.** Walk up from the name and ask the recursive resolver for NS records; the first name that has them is the zone. (The recursive resolver also answers the nameservers' A and AAAA records, so DNSSEC validation and `qname-minimisation` apply to discovery.)
2. **Nameservers.** At most 8 NS hosts (first in name order); one address each, IPv4 preferred. An address that is not public (loopback, RFC 1918, CGNAT, link-local and metadata, unique-local, multicast, reserved; `internal/platform/netguard`) is refused before and again while connecting, and counts as a failed server.
3. **Query.** Every nameserver in parallel, `RD=0`, EDNS0 (1232 bytes), UDP with a TCP retry when the answer is truncated. The ID is random, a response must echo the one question and be authoritative (`AA`) with `NOERROR` or `NXDOMAIN`; a wrong ID or question is skipped (up to 4 stray datagrams), `SERVFAIL`, `REFUSED`, a referral or a response over 16 KiB or 64 records per section fails that server.
4. **CNAMEs.** A CNAME inside the answer is followed; one that leaves the zone is followed by starting again at step 1 for the target, which is how a delegated DKIM selector reaches Concord's `_dk` zone. `LookupCNAME` returns the first hop. At most 8 hops; a loop stops with a temporary error.
5. **Compare.** Answers are compared without TTLs and in any record order. NXDOMAIN and "no such type" both count as absent.

| Result | What the caller sees |
| :--- | :--- |
| All answering servers agree | That answer (a partial result is counted when some servers failed) |
| They disagree | `inconsistent`: the check is a **mismatch** that names the servers that differ from the majority and says to make every nameserver serve the same records |
| Some fail or time out, at least one answers | The answers of those that did, `concord_dns_authoritative_partial_total` |
| All fail, or none could be queried | `model.ErrUnavailable`: the check is `error` (temporary), never `missing`, so the domain does not degrade |

**Bounds** (a domain name is customer input, so the driver must not become an SSRF or reflection tool): 100 queries per lookup (the recursive calls and every nameserver query, TCP retries included), 3 s per query, 15 s per lookup and the caller's deadline, 8 CNAME hops, 8 nameservers per zone. Hitting one is counted in `concord_dns_authoritative_limit_total{limit}` and ends the lookup with a temporary error. Names are ASCII letters, digits, hyphens, underscores and dots only (internationalized names in punycode).

**Network.** The core needs UDP and TCP 53 to public addresses; `deploy/charts/concord-core` allows exactly that and excludes the private, CGNAT, link-local and loopback ranges. KumoMTA and the other services are unchanged.

**Known limits.** The zone cut comes from the recursive resolver's NS answer, so a name that is itself a CNAME whose target is a zone apex can pick the target's zone; the authoritative answer is then lame (not `AA`) and the lookup is temporary. A nameserver that is slow to sync after a change shows as `inconsistent` until it catches up; the drift loop retries with its normal backoff. DNSSEC is not validated on the authoritative answers (only on discovery).

### MTA-STS (as built)

The edge role of concord-api ([API.md](./API.md#public-edge-endpoints)) serves each customer domain's policy at `https://mta-sts.<domain>/.well-known/mta-sts.txt`; the customer's `mta-sts.<domain>` CNAME points at the platform's `mta-sts.concord.example`, which routes to the edge ingress. The core builds the policy (`internal/core/domain/mtasts.go`):

```text
version: STSv1
mode: testing
mx: mx1.concord.example
mx: mx2.concord.example
max_age: 86400
```

- **Which domains.** Only a domain that was verified at least once and is `active` or `degraded_dns`. Every other name, including a paused or suspended domain and a host that is not well formed, gets the edge's uniform 404, so the host does not reveal which domains exist.
- **Mode.** `testing` until `CONCORD_MTA_STS_ENFORCE_AFTER` (default 336h, 14 days) after the domain's first verification, then `enforce`. TLS-RPT reports from the testing period show whether every sender reaches the MX hosts over valid TLS before failures start to block mail.
- **max_age.** 86400 (1 day) in `testing`, so a sender's cached copy picks up the switch within a day; 1209600 (14 days) in `enforce`. The edge caches responses for at most 300 seconds.
- **MX.** `CONCORD_DNS_MX_HOSTS` (the platform's inbound hosts, also used for the MX records of the plan); the defaults are `mx1`/`mx2.concord.example`.
- **id.** The first 20 hex characters of SHA-256 of the policy text, so it changes exactly when the policy does: when the mode switches to `enforce` or the MX hosts change. The DNS plan always shows the current id, and verification reports a stale `_mta-sts` TXT as a mismatch, so the drift loop tells the customer to republish it. Until they do, senders keep their cached policy for at most `max_age`.
- **Certificates.** The policy host needs a certificate valid for exactly `mta-sts.<domain>`. Once the `mta-sts` CNAME verifies, the edge obtains and renews it itself (ACME HTTP-01, after the core confirms the host) and serves it; there is no step for staff: [OPERATIONS.md](./OPERATIONS.md#edge-certificates). The same holds for `links.<domain>` (tracking), `autoconfig.<domain>` and `autodiscover.<domain>`: the CNAME check is what authorizes the certificate, so a record that stops verifying also stops it, and the certificate is removed. A platform without automation (`CONCORD_EDGE_CERTIFICATES` off) issues them with cert-manager as before.
- **Platform zone.** `mta-sts.concord.example` itself is served when the platform domain is a verified domain of the platform's own organization; its `_mta-sts` TXT comes from the same plan.

### CNAME-delegated DKIM (as built)

A domain has a DKIM mode, `direct` or `delegated` (`dkim_mode` on the domain; `PATCH /v1/domains/{id}` with `{"dkim_mode": "delegated"}` switches it). In `direct` mode the customer publishes the TXT keys and every rotation needs a DNS change. In `delegated` mode the customer publishes CNAMEs once and Concord publishes and rotates the TXT keys in its own zone.

- **Default.** A new domain is `delegated` when `CONCORD_DNS_DKIM_ZONE` is set, otherwise `direct`. Existing domains stay `direct`. Delegated needs the zone: without it the API answers `400 INVALID_ARGUMENT`.
- **Records.** The customer CNAME is `<selector>._domainkey.<domain>` to `<selector>.<label>._dk.<zone>`; Concord publishes the TXT at that target. `<zone>` is the platform's `_dk` zone (for example `_dk.concord.example`; staging uses `_dk.staging.concord.example`).
- **Selector slots.** Delegated selectors are fixed slots, `c1`/`c1e` and `c2`/`c2e` (RSA and Ed25519). A rotation alternates to the free slot, so the plan lists all four CNAMEs once: the pair that signs is required, the other pair is a standby (not required) that makes the next rotation need no customer change. A domain switched from `direct` keeps its current selectors as required and gets `c1` as standby. A manual rotation is refused with `409 ALREADY_EXISTS` while both slots hold a published key.
- **Label encoding.** `<label>` is a pure function of the domain name, at most 63 octets, and collision-free. The name is lower-cased and trailing dots are trimmed. If it has at least two labels, each of only `a-z0-9`, and the dots replaced by hyphens fit in 63 octets, the label is that readable form (`acme.com` is `acme-com`). Every other name (a hyphen, an IDN `xn--` label, a single label, a name that is too long) gets 32 characters of lower-case base32 of its SHA-256 (160 bits), which contains no hyphen. The readable form always has a hyphen and is reversible (a hyphen can only be a separator), so a readable label never equals a hashed one, and `a-b.com` (hashed) never collides with `a.b-com` (hashed) or `a-b-com`. `FuzzDelegatedLabel` and `TestDelegatedLabelHasNoCollisions` guard the length, the character set, determinism and collision-freedom.
- **Publishing.** The core writes the `_dk` TXT records through the libdns provider abstraction (`CONCORD_DNS_DKIM_PROVIDER`, `CONCORD_DNS_DKIM_PROVIDER_ZONE`, `CONCORD_DNS_DKIM_CREDENTIALS`, a secret). It only touches TXT records exactly one label below `<selector>.<label>`'s scope, reads back every write and undoes a partial one. DNSControl must not delete them: `deploy/dns/dnsconfig.js` has `IGNORE("*._dk", "TXT")` (and the staging equivalent), and `scripts/check-dns.sh` fails without it.
- **Rotation order.** The new key is published in the `_dk` zone first. Signing switches only after the verifier has seen the key through the customer's CNAME twice, 2x the TTL apart. The old key stays published for the 7-day overlap and is withdrawn when it is erased.
- **Verifier.** CNAME expected: missing is `missing` (with a hint to remove a TXT if one exists, which is a `mismatch`); a CNAME to another target is a `mismatch`; a right CNAME with no key behind it is `missing` (Concord publishes it; verify again in a few minutes); a different `p=` is a stale `mismatch`; a temporary lookup failure is an error. Direct mode where a CNAME exists is a `mismatch` with a hint to switch to `delegated`.
- **Drift loop.** The reconciler checks Concord's own `_dk` records first and repairs them through the provider only when they are missing or differ. It never writes the customer's zone.
- **Switching a live domain.** Switching `direct` to `delegated` publishes the keys at once, but the required DKIM check fails until the customer replaces the TXT with the CNAME, so the domain can degrade in between. Swap the records immediately, then verify. Switching back withdraws the keys. Deleting a domain withdraws them too.
- **Metrics.** `concord_dkim_delegated_publishes_total{source}` and `concord_dkim_delegated_publish_failures_total{source}` (`rotation`, `drift`, `switch`; no domain names). The alert `ConcordDelegatedDKIMPublishFailing` has the runbook [delegated-dkim](./runbooks/delegated-dkim.md).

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

Not built yet: a signed test message before the switch, a webhook event for rotation steps, and an emergency mode that withdraws a compromised key before its 7 days.

---

## 3. Resolution path (outbound & verification)

- **KumoMTA and the Mail Core** resolve through **Unbound** (`deploy/charts/unbound`, two pods behind a cluster-internal Service whose address is pinned in `apps.yaml`; a node-local DaemonSet could not serve KumoMTA's `hostNetwork` pods by one address; the core reads `CONCORD_RESOLVER_SERVER`, KumoMTA `KUMO_RESOLVER_SERVERS` with DNSSEC validation on): DNSSEC validation, `harden-dnssec-stripped`, `qname-minimisation`, `aggressive-nsec`, `prefetch`, and `use-caps-for-id`.
- **DANE:** KumoMTA enforces TLSA for destinations that publish DNSSEC-signed TLSA records. MTA-STS is honored otherwise.
- **DNSBL queries** use a dedicated resolver path (not public resolvers, which Spamhaus blocks) with a registered DQS key where required.

---

## 4. Automation & CI

| Workflow | What it does |
| :--- | :--- |
| `dns.yml` | `check` (offline: `dnscontrol check` and the egress cross-check) on every PR; with `vars.DNS_ENABLED`: `preview` on PRs (posted as a comment, environment `dns-plan`) and on `main`, then `push` (environment `dns-prod`, approval required). Credentials from OpenBao through GitHub OIDC |
| `infra.yml` | Egress Floating IPs and their PTRs (`deploy/infra/modules/mail`), with the rest of the infrastructure ([DEPLOYMENT.md §7](./DEPLOYMENT.md#7-mail-nodes-special-requirements)) |
| `deliverability.yml` | Every 30 min (when `vars.DELIVERABILITY_ENABLED` is `true`): DNSBL status of every egress IP, platform auth records (SPF, DMARC, DKIM, report authorization and mailbox, MTA-STS, TLS-RPT), FCrDNS, and the MTA-STS certificate's expiry. TLSA and the platform's own BIMI are not checked yet |
| Mail Core runtime | 6 h drift loop for customer domains (`internal/core/domain.Reconciler`; the zone's own nameservers when `CONCORD_DNS_VERIFY_MODE=authoritative`, else the configured validating recursive resolver). Metrics: `concord_domain_dns_checks_total{trigger,outcome}`, `concord_domain_dns_record_failures_total{purpose,status}`, `concord_domain_status_transitions_total{from,to,trigger}`, `concord_domain_dns_check_duration_seconds{trigger}`, `concord_domain_reconcile_errors_total{stage}`, and for authoritative lookups `concord_dns_authoritative_queries_total{outcome}`, `concord_dns_authoritative_query_duration_seconds{outcome}`, `concord_dns_authoritative_inconsistent_total`, `concord_dns_authoritative_all_failed_total`, `concord_dns_authoritative_partial_total`, `concord_dns_authoritative_limit_total{limit}`. Planned: `email.domain.dns_degraded` webhooks and the `concord_domain_dns_status{status}` gauge |

Provider integrations are tested with a shared **libdns contract test suite** run against a local PowerDNS container in CI, plus a nightly job against real sandbox zones for Cloudflare and Route 53.
