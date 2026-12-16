# Glossary

Terms used across the Concord documentation. Email has a lot of jargon; this page is the single place it is defined.

## Concord terms

| Term | Meaning |
| :--- | :--- |
| **Mail Core** | `concord-core`. The only service that owns tenant data and decides whether a message may be sent |
| **Adapter** | Any other Concord service. It translates one protocol (REST, MCP, SMTP, JMAP, DNS, cron) into Mail Core calls and holds no tenant database credentials |
| **Organization / tenant** | A customer account. All data is scoped to one organization |
| **Stream** | `transactional` (triggered by a user action: receipts, password resets) or `marketing` (bulk, needs consent and unsubscribe). Streams use separate IP pools |
| **Pool** | A group of egress IPs with one purpose: `probation`, `tx`, `mkt`, or `ded_<org>` |
| **Trust tier** | An organization's standing: `probation`, `verified`, `enterprise_dedicated`, `suspended` |
| **Policy gate** | One of the checks every outbound message must pass before it is queued |
| **Reason code** | The stable identifier of a rejection (`DOMAIN_NOT_ALIGNED`, `SUPPRESSED`, …), mapped to HTTP, SMTP, and MCP errors |
| **Circuit breaker** | Automatic pause of a domain's stream when bounce or complaint rates cross a threshold |
| **Suppression list** | Addresses that must not be mailed (hard bounces, complaints, unsubscribes) |
| **Ledger** | The `messages` and `message_recipients` tables: the durable record of what was accepted and what happened to it |
| **Outbox** | PostgreSQL fallback queue used when NATS cannot accept a publish |
| **Seed inbox** | A real mailbox at a major provider that Concord sends test mail to, to check inbox placement |
| **Sandbox** | Test mode (`concord_test_` keys) that runs the full pipeline without sending external mail |
| **Admin role** | `concord-api --role=admin` (the staff console backend) and `concord-mcp --role=admin` (the staff MCP server): the only callers of `AdminService`, behind Zero Trust access |
| **Edge role** | The `concord-api --role=edge` deployment that serves public, unauthenticated endpoints (unsubscribe, tracking, MTA-STS, autoconfig) |
| **Seal OpenBao** | A small OpenBao outside the cluster whose only job is to auto-unseal the production OpenBao |

## Email authentication and transport

| Term | Meaning |
| :--- | :--- |
| **SPF** | DNS record listing the servers allowed to send for a domain's envelope sender (RFC 7208) |
| **DKIM** | Cryptographic signature over a message, verified with a public key in DNS (RFC 6376) |
| **DMARC** | Policy that tells receivers what to do when SPF and DKIM do not align with the `From:` domain, and where to send reports (RFC 7489) |
| **Alignment** | The domain in `From:` matches the DKIM `d=` domain or the SPF-checked envelope domain |
| **ARC** | Chain of signatures that preserves authentication results across forwarding (RFC 8617) |
| **BIMI** | Brand logo shown by some inboxes for domains with enforced DMARC |
| **MTA-STS** | Policy published over HTTPS that tells senders to require TLS for a domain (RFC 8461) |
| **TLS-RPT** | Daily reports about TLS failures when delivering to a domain (RFC 8460) |
| **DANE / TLSA** | DNSSEC-signed record pinning a mail server's TLS key (RFC 7672) |
| **DNSSEC** | Signatures that prove DNS answers are authentic |
| **PTR / FCrDNS** | Reverse DNS for an IP; forward-confirmed when the name resolves back to the same IP |
| **EHLO** | The name a mail server announces when it connects. Must match its PTR |
| **Envelope sender / Return-Path / MAIL FROM** | The address bounces go to. Separate from the `From:` header |
| **VERP** | Encoding the recipient into the return path so a bounce identifies exactly which message failed |
| **MX** | DNS record naming the servers that receive mail for a domain |
| **MTA** | Mail transfer agent: a server that relays mail (KumoMTA outbound, Stalwart inbound) |
| **Submission** | Authenticated SMTP from a client or application on port 465/587 (RFC 6409, RFC 8314) |
| **JMAP** | Modern HTTP/JSON protocol for mailbox access (RFC 8620, 8621) |
| **Sieve** | Language for server-side mail filtering rules (RFC 5228) |
| **SMTP smuggling** | Attack that hides a second message inside one by abusing non-standard line endings |

## Deliverability

| Term | Meaning |
| :--- | :--- |
| **Hard bounce** | Permanent failure (`5xx`), such as an address that does not exist. The address is suppressed |
| **Soft bounce / deferral** | Temporary failure (`4xx`). Retried |
| **Complaint** | A recipient marked the message as spam |
| **FBL / ARF** | Feedback loop: providers report complaints to the sender in Abuse Reporting Format |
| **DNSBL / RBL** | DNS-based blocklist of IPs or domains known for spam |
| **Spam trap** | An address that exists only to catch senders with bad lists |
| **Warmup** | Raising the volume from a new IP gradually so providers learn to trust it |
| **Shaping** | Per-provider limits on connections and message rate |
| **One-click unsubscribe** | `List-Unsubscribe-Post` header that lets the inbox unsubscribe a user with one request (RFC 8058) |
| **Double opt-in** | Confirming a subscription by a link sent to the address |
| **Backscatter** | Bounce messages sent to forged senders. Avoided by rejecting during the SMTP session |
| **MPP** | Apple Mail Privacy Protection, which pre-fetches images and inflates open counts |
| **Postmaster Tools / SNDS / JMRP / CFL** | Google's, Microsoft's, and Yahoo's reputation dashboards and complaint feeds |

## Platform

| Term | Meaning |
| :--- | :--- |
| **RLS** | PostgreSQL row-level security: the database filters rows by tenant |
| **DEK / KEK** | Data-encryption key (one per record) wrapped by a key-encryption key (envelope encryption) |
| **SPIFFE ID** | Cryptographic identity of a workload, used for mTLS and authorization between services |
| **GitOps** | The cluster state is whatever is in Git; Argo CD applies it |
| **Canary** | A release that takes a small share of traffic first and is rolled back automatically if metrics degrade. Also: a synthetic check that runs continuously |
| **SLI / SLO / error budget** | A measured indicator, its target, and the allowed amount of failure |
| **RPO / RTO** | Maximum acceptable data loss and time to restore after a disaster |
| **PITR** | Point-in-time recovery of a database from backups and WAL |
| **MCP** | Model Context Protocol: the standard by which AI agents discover and call tools |
| **Expand/contract** | Migration style: add the new schema first, remove the old only in a later release |
| **Break-glass** | Emergency access that bypasses normal controls, with approval, alerting, and review |
