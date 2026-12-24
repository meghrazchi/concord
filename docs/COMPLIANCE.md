# Compliance, Privacy & Abuse Handling

> Decisions: [ADR-003](./adr/ADR-003-multi-tenant-b2b-isolation-postgres-rls.md) · [ADR-023](./adr/ADR-023-deliverability-policy-as-code.md) · [ADR-026](./adr/ADR-026-platform-admin-plane-and-abuse-desk.md) · Related: [DELIVERABILITY.md](./DELIVERABILITY.md) · [OPERATIONS.md](./OPERATIONS.md)

This guide lists the legal and policy obligations of running an email platform and how Concord meets each one in the product. It is an engineering document, not legal advice: the published Terms, Privacy Policy, and DPA must be reviewed by counsel before launch.

## 1. Roles

- For customer mail, contacts, and mailboxes, **Concord is a data processor** and the customer organization is the controller. A Data Processing Agreement (DPA) is part of the Terms.
- For account, billing, and security-log data, **Concord is a controller**.
- Sub-processors (hosting provider, off-site storage, DNS/WAF provider, billing provider, paging and status-page vendors) are listed publicly, and customers are notified 30 days before a change.
- The billing provider, when one is configured ([ADR-027](./adr/ADR-027-usage-metering-and-billing-boundary.md)), receives only an opaque organization ID, the organization's display name, a UTC day and a recipient count per day. It never receives recipients, message content, domains or user data, and Concord never stores card data. The `file` driver sends nothing to anyone. Naming a provider adds it to the public sub-processor list 30 days before it receives data. The provider is Stripe ([ADR-027 addendum](./adr/ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-stripe-is-the-billing-provider), decided 2026-12-16). Stripe is a sub-processor of account and billing data only: the organization's billing contact, its display name and opaque references. It receives no message data. Card data is entered on pages Stripe hosts and Concord never stores it. Stripe joins the public list 30 days before it receives data, so the `stripe` driver stays off in an environment until then. Webhook event IDs (no personal data) are kept 14 days to refuse a replayed event.
- Customer content is never sent to third-party AI services ([ADR-009](./adr/ADR-009-native-mcp-server-and-deferred-self-hosted-ai.md)).

## 2. Data subject rights

| Right | Mechanism | Scope |
| :--- | :--- | :--- |
| Erasure of a data subject | `POST /v1/contacts/{id}/erase`; the mailbox erase request for hosted mail ([below](#mailbox-retention-erasure-and-export)) | The contact and its audience memberships, or every message of one mailbox. Suppression entries are kept, because forgetting an unsubscribe would cause unlawful mail. Erasing one address across the message log and stored bodies is not built |
| Erasure of a console account | `POST /console/v1/account/erase` (the signed-in user, with their address and password again) | The account is anonymised: address, password, second factors, passkeys, sessions, tokens, OAuth grants, memberships and invitations to the address are removed. Refused while the user is the only owner of an organization. The audit log keeps the opaque user ID; the identity security trail keeps its earlier events |
| Export of an organization or a person | `POST /v1/privacy/exports` with `subject` `organization` or `user` ([below](#organization-and-user-exports)) | A ZIP of JSON files, downloadable for 24 h |
| Access request for one address | `POST /v1/contacts/{id}/export`; the mailbox export request | The contact record, or the mailbox as mbox |
| Organization deletion | `DELETE /console/v1/orgs/{org}?confirm=<slug>` (owner) | 30-day soft delete, then hard purge of all tenant rows, blobs, search documents, attachments, exports and mail server accounts; audit logs kept per §3 |
| Backups | Expiry | Backups are deleted after 35 days, which bounds how long erased data can persist |

The mail search index follows mailbox deletion: when a mailbox (or, with its domains, an organization) leaves the core's state, concord-inbox erases its documents from the index by filter before it deletes the account, retrying until it succeeds, and alerts if it keeps failing (`ConcordInboxSearchEraseFailing`); for a purged organization it also erases the organization's documents as a whole, which reaches documents of a mailbox that had no account left; see [INBOX.md §7](./INBOX.md#7-search).

### Mailbox retention, erasure and export

The mail stored in a hosted mailbox (Stalwart, and its documents in the search index) follows three rules that the Mail Core owns and `concord-inbox` carries out ([INBOX.md §9](./INBOX.md#mailbox-retention-erase-and-export), [runbook](./runbooks/inbox-lifecycle.md)):

- **Retention.** A mailbox's `retention_days` (0 to 3650, set by the tenant, 0 keeps mail) makes the mail server and the index drop every message older than that, within minutes of it becoming due. Retention applies to the mail itself; the audit log and the request records below follow their own schedule in §3.
- **Erasure on request.** `POST /v1/domains/{id}/mailboxes/{mailbox_id}/data-requests` with `{"kind":"erase"}` deletes every message of one mailbox from the mail server and the search index and keeps the mailbox. It is the tool for the "mailbox content if requested" part of the erasure right above, and is reported `completed` only after the mail and its index documents are gone.
- **Export.** The same call with `{"kind":"export"}` writes the mailbox as one mbox file (mboxrd, one "From" separator line per message). The signed download link is valid for 24 hours and tenant-scoped; the file is deleted when the link expires, which the request records as `expired`. A message too large to export fails the request rather than producing an incomplete file.

Both requests need `inbox:write` (organization owners and admins, and keys carrying it; a key bound to a domain reaches only that domain's mailboxes), are idempotent per mailbox and kind, and are audited at request and at completion (`inbox.mailbox_erase_request`, `inbox.mailbox_export_request`, `inbox.mailbox_erase_done`, `inbox.mailbox_export_done`, `inbox.mailbox_export_expired`, `inbox.mailbox_data_failed`) without addresses, message content or download links in the log. The request rows keep the counts, status and timestamps (not the link once it has expired) for the audit period. Backups of Stalwart's database and blob bucket still hold erased mail until they expire ([OPERATIONS.md §3](./OPERATIONS.md#3-backup-restore--disaster-recovery)), which is why the backup retention bounds how long erased mail can persist.

Erasure and export are covered by an e2e test that plants a marker address in every store and asserts it is gone, or exported, everywhere.

### Organization and user exports

An export is a job: `POST /v1/privacy/exports` answers `202` with a `pending` export, the Mail Core builds the archive in the background (usually within seconds), and `GET /v1/privacy/exports/{id}/download` returns it. A request while one of the same subject is pending returns that one.

- **Who.** The organization's export needs `privacy:export` (owner and admin roles, or an API key with the scope; no OAuth grant and no MCP tool has it). A signed-in member can export their own data, and sees only their own exports.
- **Organization archive.** The organization, API keys (never their secrets), domains, suppressions, the audit log, contacts, templates with their versions, campaigns, webhook endpoints (never their secrets), mailboxes and aliases, members and pending invitations. It does **not** hold message bodies, the message log or the mail in mailboxes; export a mailbox with its own request.
- **User archive.** The profile, memberships, sessions, passkeys (names and dates only), the security events of the account and the user's own actions in the organization the export was asked in.
- **Limits and expiry.** An archive over 32 MiB fails with `failure_code` `too_large`; three failed attempts give `internal`. The archive is deleted 24 hours after it is built. The download is an authenticated request, not a signed link, so there is no bearer URL to leak.
- **Audit.** `privacy.export_request`, `privacy.export_done`, `privacy.export_failed`, `privacy.export_download` and `privacy.export_expired`, with no content or addresses.

## 3. Data retention schedule

Enforced by partition drops (`pg_partman`), object lifecycle rules, and the purge job. Defaults are shown; items marked ⚙ are configurable per organization within the stated bounds.

| Data | Default retention | Notes |
| :--- | :--- | :--- |
| Transactional message bodies and attachments | 30 days ⚙ (0–90 days) | `tx_body_purge_days`; metadata remains |
| Marketing message bodies | 90 days | One rendered copy per campaign variant, not per recipient |
| `messages`, `message_recipients`, `email_events` | 13 months | Monthly partitions. Click and open events (`opened`, `clicked`) are `email_events` rows, so they follow the same retention and are deleted with the organization; see [Click and open tracking](#click-and-open-tracking) |
| Inbound route attachments (`concord-inbound`) | 7 days | Bucket TTL; pre-signed URLs last 15 minutes and are not re-issued. Also deleted with the organization |
| Mailbox content | Until the user deletes it ⚙ (`retention_days` per mailbox, 0 to 3650, enforced by the mailbox lifecycle loop of concord-inbox) | Trash and Junk purge after 30 days. Mailbox export files: 24 hours (link lifetime; the bucket TTL of 3 days is the backstop) |
| `webhook_deliveries` payloads | 30 days | |
| `audit_logs` | 24 months | Append-only; survives organization deletion; staff access and staff overrides appear in the organization's own log with `actor_type = staff` (ADR-026, [ADR-032](./adr/ADR-032-settings-catalog-defaults-and-layered-overrides.md); overrides are design, not built yet) |
| `usage_daily` | Life of the organization | Counters only (no addresses or content); deleted with the organization; billing keeps its own records |
| `credit_ledger` (migration `00047`) | The legal retention period for financial records, set with the billing records (this document gives no number for them yet) | Survives an organization purge like `audit_logs` (financial record). Append-only: no `UPDATE`, `DELETE` or `TRUNCATE` for any role, mistakes are fixed by a reversing entry ([ADR-027 addendum](./adr/ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-credits-and-gift-credits)). Holds amounts, opaque IDs, the staff ID and a reason that must not contain personal data. Staff grants and reversals are also in the organization's `audit_logs` |
| DMARC and TLS-RPT reports | 13 months (395 days from the report period's first day) | Counts per day and source IP or TLS result only: no message content and no recipient addresses. Source IPs are those of sending mail servers. Purged by the feedback purge job, deleted with the organization (cascade) |
| `contacts`, `audiences`, `audience_members` | Until deleted by the organization or erased | Personal data: address, free-form attributes (at most 16 KB), timezone and consent provenance (`consent_source`, `consent_at`, `consent_ip`). Never logged or put in metrics or traces. Deleted with the organization (cascade), by `DELETE /v1/contacts/{id}`, and by `POST /v1/contacts/{id}/erase` (`ContactService.EraseContact`; export is `POST /v1/contacts/{id}/export`). Erasing a contact whose person unsubscribed, bounced or complained keeps the address on the suppression list (the entry is created first when only the contact carried the status), because forgetting an opt-out would let the next import mail the person again; erasing the rest of one address's data (the message log and stored bodies) is not built yet. Unsubscribes, hard bounces and complaints keep the contact row so a suppressed person is not re-added |
| Contact import jobs and files | Job rows: life of the organization; uploaded CSV: deleted when the job ends | The file sits in the object store under `contact-imports/` only while the job is queued or running; row errors keep the row number, field and code, never the cell |
| Application logs (PII-redacted) | 30 days | |
| Metrics / traces | 13 months / 14 days | |
| Suppression list | Indefinite (hashed after erasure) | Legal basis: compliance with anti-spam law |
| Abuse case evidence | 24 months after resolution | Legal-hold flag stops deletion |
| Deleted organization data | 30 days after deletion request | |

**Organization deletion.** Only the organization's owner can delete it (console `DELETE /console/v1/orgs/{org}?confirm=<slug>`). The organization is locked immediately (credentials stop authenticating, sends are refused) and kept for 30 days, during which staff can restore it. After that the organization purge job ([OPERATIONS.md §6](./OPERATIONS.md#organization-suspension-deletion-and-purge)) deletes message bodies from the blob store and then all PostgreSQL rows of the organization. Within minutes of the purge, with no operator action, everything else is removed too: the Mail Core deletes whatever else its blob store holds under the organization's prefix, and concord-inbox erases the organization's search documents, deletes its inbound attachments and mailbox exports from object storage, and deletes its Stalwart accounts, lists and domains (the mail itself with them). The Mail Core records the purge (an organization ID and a time, no other data) in the same transaction that deletes the organization, and keeps the record until concord-inbox reports the cleanup done, so a service that was down at the time finishes it when it returns; failures alert (`ConcordOrganizationPurgeFailing`, `ConcordInboxOrgCleanupStalled`, `ConcordInboxOrgCleanupFailing`). What remains after the purge: `audit_logs` (24 months, including the deletion and purge events); backups until they expire (35 days); and DNS records Concord published in the customer's zone, which belong to the customer. A domain deleted on its own revokes its API keys and keeps nothing but its audit entries.

**DMARC and TLS-RPT reports** are purged by the feedback purge job in the Mail Core (`internal/core/feedback.Purger`, `CONCORD_FEEDBACK_PURGE`, [OPERATIONS.md §6](./OPERATIONS.md#feedback-report-purge)): every hour it deletes, oldest first and in batches, every report whose period began more than 395 days ago, with its rows. A report arriving later than that is stored and removed by the next pass. The stored rows are described in [DELIVERABILITY.md §4.8](./DELIVERABILITY.md#48-dmarc-and-tls-rpt-reports); reporter organization names and report IDs are the providers', not personal data.

**Message bodies** are purged by the body purge job in the Mail Core (`internal/core/retention`, [OPERATIONS.md §6](./OPERATIONS.md#message-body-purge)). A body is due when its retention has passed (transactional: the organization's `tx_body_purge_days`, 0 to 90 days, default 30; marketing: 90 days) and no recipient is still queued or deferred, so a message waiting for a retry keeps its content. The 90-day maximum is a hard ceiling: after 90 days a body is purged whatever its recipients' states, and a recipient still waiting then bounces with "message content expired before delivery" instead of being retried. Days are periods of 24 hours from intake. The job deletes the body from the blob store first and then marks the message (`blob_key` cleared, `body_purged_at` set), so a crash between the two steps leaves a message that the next pass finishes, and no body is ever left without a message pointing at it. Metadata (the `messages`, `message_recipients` and `message_events` rows, including the subject hash and size) remains for its own retention. With S3 object storage, a bucket lifecycle rule expires every body object after 100 days as a backstop to the job ([OPERATIONS.md](./OPERATIONS.md#object-storage-message-content)); stored bodies are encrypted per object under keys bound to the organization, so a body copied out of the bucket is unreadable without the key manager. `tx_body_purge_days` is stored per organization in `organizations` and changed in the database until the settings API exposes it.

### Click and open tracking

Tracking records whether a recipient opened a message or followed a link, which is personal data about that person. It is off by default: the customer opts in per domain and can opt a message out. The platform never turns it on by itself.

- **What is stored.** One `email_events` row per event: the type (`opened` or `clicked`), the recipient address as for every message event, the time, and a detail of the form `class=human|likely_bot|prefetch` plus, for a click, the position of the link. No IP address, no User-Agent and no destination URL is stored, logged or put in a metric or trace: the edge passes the User-Agent to the core, which keeps only its class. The destination of a click lives only inside the signed link of the delivered message. Retention is that of `email_events` (13 months, see §3), and the events are deleted with the organization.
- **Machine opens.** Apple Mail Privacy Protection and security scanners fetch pixels and links without a person acting, so such events are recorded with the class `prefetch` or `likely_bot` instead of being dropped. They say nothing about a person and must not be used to profile one.
- **Consent is the sender's duty.** Whether a recipient must consent to being tracked (ePrivacy and GDPR in the EU and UK, similar rules elsewhere) depends on the sender and the recipient's location. The customer is the controller: turning tracking on is its declaration that it has a lawful basis and has told recipients in its privacy notice, and the acceptable use rules below apply. Concord provides the switch per domain and per message (`tracking: false`), tracks nothing by default, tracks transactional mail only when the message asks for it, never rewrites unsubscribe links, and records no further events for a recipient who is suppressed or has unsubscribed.
- **Processing.** Tracking events are among the personal data Concord processes on the customer's behalf; the sub-processors are those of the platform.

## 4. Anti-spam law and acceptable use

| Obligation | Source | Enforcement in the product |
| :--- | :--- | :--- |
| Working unsubscribe honoured promptly | CAN-SPAM, CASL, GDPR/ePrivacy, Gmail/Yahoo sender rules | RFC 8058 one-click, processed in seconds, policy gate 10 |
| Sender identification and postal address in marketing mail | CAN-SPAM, CASL | Template lint + policy gate 10 |
| Consent with provenance for marketing | GDPR/ePrivacy, CASL | `contacts.consent_*` required; double opt-in for imports of unknown provenance. Concord can send the confirmation email (`POST /v1/contacts/{id}/confirmation`) as a transactional message: it is a one-time reply to the person's own sign-up, holds a single link and no promotion, and is limited to one per contact per 10 minutes and five per day. It is never sent to a suppressed address |
| No deceptive headers or subjects | CAN-SPAM | `From:` must be a verified domain; lookalike and content checks |
| No purchased, scraped, or harvested lists | AUP | Import hygiene, trap detection, bounce/complaint breakers |
| Transactional stream only for transactional content | AUP, deliverability | Stream-scoped credentials; content classifier flags marketing content on the `tx` stream |

The **Acceptable Use Policy** bans spam, phishing, malware, and illegal content, and it gives Concord the right to pause sending immediately. The automatic controls in [DELIVERABILITY.md §5](./DELIVERABILITY.md#5-abuse-prevention-platform-never-sends-spam) implement it.

### Abuse desk workflow

1. Signals open an `abuse_cases` row automatically: breaker trip, anomaly hold, DNSBL listing, a report to `abuse@` (ARF reports are parsed and matched to the tenant by VERP), or a signup that fails automatic verification.
2. Sending for the affected stream is already paused by the breaker where relevant. A staff member with the `abuse` role reviews the evidence in the staff console (message samples require an audited access grant).
3. Outcomes: resume (false positive), resume after remediation (the tenant cleans the list; a reduced quota applies for 7 days), or suspend the organization. Every action is audited and the tenant is notified with the reason.
4. Targets: external reports acknowledged within 1 business day; phishing or malware reports acted on within 1 hour (P1).

`abuse@` and `postmaster@` exist on every platform domain (RFC 2142), and the abuse contact is published in RDAP for the IP ranges.

## 5. Security incidents & breach notification

- A confirmed personal-data breach starts a 72-hour clock for notifying the supervisory authority (GDPR Art. 33) where Concord is the controller. Where Concord is the processor, affected customers are notified without undue delay and within 48 hours.
- The incident commander owns the clock. The security runbook includes the notification templates and the evidence checklist.
- Vulnerability reports go to the contact in [`SECURITY.md`](../SECURITY.md) and `/.well-known/security.txt`, with a 90-day coordinated disclosure policy.

## 6. Legal requests, data location & certification path

- **Legal requests:** handled only by designated staff, recorded as an `abuse_cases` row of kind `legal_request`, and limited to the minimum data required. Customers are notified unless the law forbids it. A legal hold suspends retention deletion for the named data.
- **Data location:** all customer data, including backups, stays in the jurisdiction of the deployed region pair (for example, two EU regions). The region pair is a deployment parameter in `deploy/infra`.
- **Encryption:** TLS in transit everywhere (mesh mTLS inside the cluster); disk encryption at rest on all nodes; envelope encryption for secrets and keys. Mail to remote servers uses opportunistic TLS, with MTA-STS and DANE enforced where the recipient publishes them.

### Certification path

| When | Milestone |
| :--- | :--- |
| Before GA | Policies written, access reviews and change management evidenced by Git history, penetration test |
| GA + 6 months | SOC 2 Type I |
| GA + 18 months | SOC 2 Type II; ISO 27001 if customers require it |

Most SOC 2 evidence is produced by the system as built: every change is a reviewed pull request, access is time-boxed and logged, backups are tested by scheduled jobs, and alerts link to runbooks.
