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

| Operator | Example | Matches |
| :--- | :--- | :--- |
| Words, `"phrases"` | `invoice`, `"q3 report"` | Words of the subject, sender, recipients' names and body text (typo-tolerant in Meilisearch); a phrase needs its words adjacent |
| `from:` `to:` | `from:ana@example.org`, `from:stripe.com`, `to:"ana silva"` | With `@`: that address exactly. Otherwise the address's domain or a parent domain (`stripe.com` matches `billing.stripe.com`), or every word in the display name and local part. `to:` covers To and Cc |
| `subject:` | `subject:invoice`, `subject:"q3 report"` | Every word is a word of the subject |
| `has:attachment`, `type:` | `type:pdf` | Any attachment; an attachment with that extension |
| `in:` | `in:inbox`, `in:junk` | `inbox`, `sent`, `drafts`, `junk` (`spam`), `trash` (`bin`), `archive` |
| `is:` | `is:unread`, `is:read`, `is:starred` | Flags |
| `tag:` | `tag:work`, `tag:$flagged` | A mailbox keyword |
| `before:` `after:` | `after:2026-01-01` | Received before the start of the day, or on or after it (UTC); `YYYY-MM-DD` or `YYYY/MM/DD` |
| `larger:` `smaller:` (`size:` = `larger:`) | `larger:5mb` | Size in bytes, `kb`, `mb` or `gb` (1024-based), up to 1024 GB |
| Boolean | `invoice OR receipt`, `-newsletter`, `NOT (a OR b)`, `(from:a.com OR from:b.com) is:unread` | Juxtaposition and `AND` are AND; `OR`; `-` and `NOT` negate; parentheses group. Operators are upper case (`or` is a word). `NOT` binds tightest, then AND, then OR |

**How a query is run.** The query is parsed in Go (`internal/search/query`) into a typed syntax tree and refused with an error that names the problem and its position when it is malformed: an unknown field (`foo:bar`; text containing `:` after letters must be quoted), a bad value (`in:` outside the list, an invalid date or size), an unterminated quote, unbalanced parentheses. Every query is bounded: 1,024 bytes (also after normalisation), 32 terms, 8 levels of nesting, 254 bytes per value, 8 words per phrase. Field predicates compile to a Meilisearch filter from typed values: attribute names come from a fixed list and every value is a quoted, escaped string literal or a number, so nothing typed can become filter syntax. Free text inside `OR` cannot be expressed by one Meilisearch search, so the tree is expanded into at most 8 alternatives that run as one federated multi-search (deduplicated, ranked together); a query that would need more is refused (`(a OR b) (c OR d) (e OR f) (g OR h)`).

**Isolation.** A search covers one organization and the mailboxes the caller may read (at most 256), taken from the authenticated principal, never from the request. Each search is sent with a tenant token signed in process by a search-only key and valid for one minute; its search rule is `org_id = … AND mailbox_id IN […]`, and Meilisearch adds it to every query, so even a request whose filter were fully attacker-controlled could not read outside it (proved against a real Meilisearch by `TestTenantTokenCannotBeWidened`). The same scope is also put in front of every compiled filter, and hits outside it are dropped. The indexing services hold a separate key limited to the index's documents, settings and tasks; neither key can manage keys, and the master key is never given to a Concord service ([THREAT_MODEL.md T43](./THREAT_MODEL.md)).

**What is indexed.** One document per message per mailbox, with an ID derived from organization, mailbox and message IDs (so retries are idempotent): sender and recipients (at most 100), subject (1 KiB), the first 64 KiB of clean body text (ADR-006), attachment extensions (32), keywords (32), flags, folder role, size and date, plus derived word and domain lists for the filters. The body text is searchable but never returned: hits carry the reference, subject, sender, date, folder and flags only. Values over a cap are cut at a character boundary; identifiers outside `[A-Za-z0-9._:-]{1,128}` are refused.

**Indexing.** `concord-inbox` submits each delivered, changed or deleted message to a micro-batching indexer: a batch is written when it reaches 500 operations or 250 ms after its first one, operations on the same message coalesce, transient errors are retried with backoff, and submissions block when the queue (4,096) is full. The submitter returns once its batch is applied, so the inbound hook is acknowledged only after indexing. Messages are searchable about one second after delivery. Deleting a mailbox or an organization (retention purge, GDPR erasure) deletes its documents by filter and returns once Meilisearch has applied it. The index settings (searchable, filterable and sortable attributes, ranking rules) are applied idempotently at start. The index can be rebuilt from the mailboxes at any time (`concordctl search reindex`). IMAP `SEARCH` is answered by Stalwart directly and keeps working if Meilisearch is down.

**Latency.** The objective is p99 < 45 ms at the search port (`concord_search_query_duration_seconds`; alerts in `deploy/observability/rules/alerts/concord-search.yaml`, runbook [search.md](./runbooks/search.md)). `TestSearchLatency` (`internal/search/meili`, integration tag) indexes a generated fixture (10 mailboxes and 10,000 messages per organization, Zipf vocabulary, about 600 bytes of body text per message) into Meilisearch v1.59 and runs a mix of query shapes in one user's scope; size it with `CONCORD_SEARCH_LOAD_DOCS`:

| Fixture | p50 | p95 | p99 | Machine |
| :--- | :--- | :--- | :--- | :--- |
| 20,000 messages (CI default) | 1.3 ms | 2.9 ms | 4.2 ms | Apple M4 laptop, Docker Desktop |
| 100,000 messages | 1.3 ms | 2.2 ms | 3.5 ms | same |
| 1,000,000 messages (exit criterion) | not yet measured | | | the development machine lacked the disk (a 200,000-message run exhausted 2 GB free); run it on a host with at least 10 GB free |

```bash
CONCORD_SEARCH_LOAD_DOCS=1000000 TESTCONTAINERS_RYUK_DISABLED=true \
  go test -tags integration -run TestSearchLatency -v -timeout 2h ./internal/search/meili/
```

## 8. Migration from another provider

`concordctl mailbox import` copies mail over IMAP from Google Workspace, Microsoft 365, or any IMAP server:

1. Create the mailboxes in Concord and lower the TTL of the old MX records.
2. Run a first pass while the old provider is still receiving (folders, flags, and dates are preserved; the import is resumable and rate-limited to the source's limits).
3. Switch MX to Concord.
4. Run a final pass to copy what arrived in between. Messages are matched by `Message-ID` and size, so nothing is duplicated.

## 9. Retention and deletion

Trash and Junk are purged after 30 days. Organization admins can set a retention policy per mailbox. A deleted mailbox is recoverable for 30 days, then purged from PostgreSQL, blob storage, and the search index. See [COMPLIANCE.md §3](./COMPLIANCE.md#3-data-retention-schedule).
