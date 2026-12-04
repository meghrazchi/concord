# Inbox Guide — Mailboxes, Inbound Mail, Webmail & Search

> Decisions: [ADR-002](./adr/ADR-002-dual-mail-engines-stalwart-and-kumomta.md) · [ADR-005](./adr/ADR-005-attachment-storage-seaweedfs-and-clamav.md) · [ADR-006](./adr/ADR-006-fulltext-search-meilisearch-and-ast-filters.md) · [ADR-007](./adr/ADR-007-web-ui-react19-vite-pwa-and-mjml.md) · Related: [DNS.md](./DNS.md) · [DELIVERABILITY.md §6](./DELIVERABILITY.md#6-inbound-keeping-inboxes-clean)

## 1. How the inbox is built

```mermaid
flowchart LR
    NET["Internet MTAs"] -->|"MX :25"| ST["Stalwart<br/>MX · IMAP · POP3 · JMAP"]
    CLI["Mail clients"] -->|"IMAPS 993 / POP3S 995"| ST
    WEB["Webmail PWA"] -->|"JMAP via concord-api"| ST
    ST -->|"scan"| AV["ClamAV"]
    ST -->|"inbound hooks"| IN["concord-inbox"]
    IN -->|"desired state, routes"| CORE["concord-core"]
    IN --> ME["Meilisearch"]
    IN -->|"parsed JSON"| WH["Customer webhooks"]
    ST -->|"outbound relay :2525"| SM["concord-smtp"] --> CORE
    ST --- PG[("PostgreSQL")] & S3[("SeaweedFS")]
```

- **Stalwart** stores and serves mail. It runs unmodified.
- **The Mail Core** owns the desired state: which mailboxes, aliases, and quotas exist. `concord-inbox` reconciles Stalwart to match, so Stalwart is never configured by hand.
- **Mail sent from a mailbox** goes back through `concord-smtp` and the core's policy gates.

## 2. Mailboxes and aliases

| Object | Notes |
| :--- | :--- |
| Mailbox | `local@domain`, quota (default 10 GB), owner user, active flag |
| Alias | One address → one or more targets; `*` as catch-all (off by default, because catch-alls attract spam) |
| Shared mailbox | A mailbox several users can open, with per-user read/send-as rights |
| App password | Per-device credential for IMAP/POP3/SMTP clients; revocable individually. The account password and passkeys are for the console and webmail only |

Create with `POST /v1/domains/{id}/mailboxes` or in the console. Provisioning reaches Stalwart within seconds; the mailbox status shows `provisioning` until the reconciler confirms.

A domain needs MX records before it can receive ([DNS.md](./DNS.md)). Domains are assigned to a Stalwart shard (`domains.shard_id`); moving a domain between shards is an online operation run by `concordctl mailbox move-domain`.

## 3. Connecting a mail client

| Protocol | Host | Port | Security |
| :--- | :--- | :--- | :--- |
| IMAP | `imap.concord.example` | 993 | TLS |
| POP3 | `pop.concord.example` | 995 | TLS |
| SMTP submission | `smtp.concord.example` | 465 (or 587) | TLS (STARTTLS) |
| JMAP | `api.concord.example` | 443 | TLS |

With the autoconfig and SRV records published, Thunderbird, Apple Mail, and Outlook find these settings from the email address alone. Plain-text ports (143, 110) are not open.

## 4. Inbound pipeline

Every message arriving on port 25 goes through these steps before it is accepted. Rejections happen during the SMTP session, so Concord never accepts a message and bounces it later (no backscatter).

1. Connection checks: rate limits per source IP, DNSBL lookup, valid `HELO`, bare-`LF` rejection.
2. Recipient exists (mailbox, alias, or inbound route); otherwise `550 5.1.1`.
3. SPF, DKIM, ARC, and DMARC evaluation. `p=reject` is honoured; `p=quarantine` goes to Junk.
4. ClamAV scan of every attachment, plus magic-byte and archive-bomb checks. Infected mail is rejected (`554 5.7.1`). If the scanner is down, the reply is `451 4.3.0` and the sender retries.
5. Spam scoring (Stalwart filter: reputation, URIBL, Bayes per mailbox, header heuristics). Above the reject threshold → `550`; above the junk threshold → Junk folder.
6. Sieve rules (user and organization), then delivery to the mailbox or to an inbound route.
7. `concord-inbox` receives the hook, indexes the message for search, and updates usage counters.

Size limit: 25 MB by default. Quota exceeded: `452 4.2.2`, and the user and the organization admin are warned at 90%.

## 5. Inbound routes (mail to webhook)

Map an address pattern to an HTTPS endpoint:

```json
POST /v1/inbound-routes
{"domain_id":"dom_…","match_pattern":"reply+*@tickets.acme.com",
 "webhook_url":"https://app.acme.com/hooks/mail","strip_replies":true}
```

The `email.inbound_parsed` event contains envelope and header fields, the authentication verdicts, `text` and sanitized `html`, the reply with quoted history removed (`stripped_text`), and attachment metadata with pre-signed download URLs valid for 15 minutes. Signing and retries are the same as other webhooks ([API.md §5](./API.md#5-webhooks)). Routed mail is not stored in a mailbox unless the route says so.

## 6. Webmail

- React PWA served from `app.concord.example`; installable; works offline for reading cached mail and queuing drafts.
- Talks JMAP through `concord-api`, which checks the session and the user's mailbox rights on every request.
- Message HTML is sanitized (allowlist) and rendered in a sandboxed iframe with no script execution. Remote images are blocked until the user allows them, and then loaded through the image proxy so the sender never sees the user's IP address.
- Warnings are shown for lookalike domains, display-name impersonation of people in the organization, failed DMARC, and `Reply-To` on a different domain.
- "Report spam" and "Not spam" train the mailbox's filter.

## 7. Search

```text
from:stripe.com has:attachment type:pdf after:2026-01-01 invoice
```

| Operator | Example |
| :--- | :--- |
| `from:` `to:` `subject:` | `from:ana@example.org`, `subject:"q3 report"` |
| `has:attachment`, `type:` | `type:pdf` |
| `in:` | `in:inbox`, `in:junk` |
| `is:` | `is:unread`, `is:starred` |
| `before:` `after:` | ISO dates |
| `larger:` `smaller:` | `larger:5mb` |
| Boolean | `invoice OR receipt`, `-newsletter` |

The query is parsed into a validated AST in Go and compiled to a Meilisearch filter; user input is never concatenated into a filter string. Every search uses a short-lived tenant token that restricts results to the caller's organization and to the mailboxes the user may read. IMAP `SEARCH` is answered by Stalwart directly and keeps working if Meilisearch is down.

Messages are searchable about one second after delivery. The index can be rebuilt from the mailboxes at any time (`concordctl search reindex`).

## 8. Migration from another provider

`concordctl mailbox import` copies mail over IMAP from Google Workspace, Microsoft 365, or any IMAP server:

1. Create the mailboxes in Concord and lower the TTL of the old MX records.
2. Run a first pass while the old provider is still receiving (folders, flags, and dates are preserved; the import is resumable and rate-limited to the source's limits).
3. Switch MX to Concord.
4. Run a final pass to copy what arrived in between. Messages are matched by `Message-ID` and size, so nothing is duplicated.

## 9. Retention and deletion

Trash and Junk are purged after 30 days. Organization admins can set a retention policy per mailbox. A deleted mailbox is recoverable for 30 days, then purged from PostgreSQL, blob storage, and the search index. See [COMPLIANCE.md §3](./COMPLIANCE.md#3-data-retention-schedule).
