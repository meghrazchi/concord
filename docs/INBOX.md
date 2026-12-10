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

Inbound mail is enabled per domain with `PATCH /v1/domains/{id}/inbound` (`{"enabled":true}`); a domain must be verified first (`DOMAIN_NOT_VERIFIED` otherwise), and each domain gets a Stalwart shard (`default` unless the platform assigns another). Mailboxes, aliases and routes can only be created on an enabled domain.

| Endpoint | Scope |
| :--- | :--- |
| `GET`, `PATCH /v1/domains/{id}/inbound` | `inbox:read`, `inbox:write` |
| `POST`, `GET /v1/domains/{id}/mailboxes`; `GET`, `PATCH`, `DELETE /v1/domains/{id}/mailboxes/{mailbox_id}` | `inbox:read`, `inbox:write` |
| `POST`, `GET /v1/domains/{id}/aliases`; `DELETE /v1/domains/{id}/aliases/{alias_id}` | `inbox:read`, `inbox:write` |
| `POST`, `GET /v1/domains/{id}/inbound-routes`; `GET`, `DELETE /v1/domains/{id}/inbound-routes/{route_id}` | `inbox:read`, `inbox:write` |
| `POST`, `GET /v1/domains/{id}/mailboxes/{mailbox_id}/app-passwords`; `DELETE /v1/domains/{id}/mailboxes/{mailbox_id}/app-passwords/{app_password_id}` | `inbox:credential` (create, revoke), `inbox:read` (list) |

IDs are prefixed `mbx_`, `als_`, `rte_` and `apw_`. A local part is unique per domain across mailboxes, aliases and routes (`ALREADY_EXISTS`). Quotas run from 1 MiB to 1 TiB (default 10 GiB). Alias targets are 1 to 20 mailboxes of the same organization, so an alias can never forward mail outside the platform; the catch-all alias `*` is off until created explicitly (the MCP tool asks for confirmation).

A new or changed mailbox shows status `provisioning` until `concord-inbox` has applied it to Stalwart, then `active`, or `failed` with a short reason. The reconciler is level-triggered: every pass (`CONCORD_INBOX_RECONCILE_INTERVAL`) reads the shard's whole desired state from the core's `InboxSyncService`, diffs it against the principals Concord manages in Stalwart and applies the difference; principals Concord did not create are never touched, and one pass deletes at most `CONCORD_INBOX_RECONCILE_MAX_DELETES` of them. A status report older than the mailbox's last change is ignored, so a slow pass cannot overwrite a newer edit.

An inactive mailbox (`active: false`) keeps its mail but receives nothing: addresses resolve as unknown. Deleting a mailbox removes it from the core at once and from Stalwart on the next pass, after its documents are erased from the search index ([§7](#7-search)); the 30-day recovery window of §9 is not built yet, so treat deletion as final.

A domain needs MX records before it can receive ([DNS.md](./DNS.md)). Moving a domain between shards (`concordctl mailbox move-domain`) is not built yet.

## 3. Connecting a mail client

| Protocol | Host | Port | Security |
| :--- | :--- | :--- | :--- |
| IMAP | `imap.concord.example` | 993 | TLS |
| POP3 | `pop.concord.example` | 995 | TLS |
| SMTP submission | `smtp.concord.example` | 465 (or 587) | TLS (STARTTLS) |
| JMAP | `api.concord.example` | 443 | TLS |

With the autoconfig records published ([DNS.md](./DNS.md#mail-client-autoconfig-as-built)), Thunderbird and Outlook find these settings from the email address alone; they answer only for domains with inbound mail. For other clients (Apple Mail) the DNS plan also carries RFC 6186 SRV records (`_imaps._tcp`, `_pop3s._tcp`, `_submissions._tcp`, `_submission._tcp`, `_autodiscover._tcp`). Plain-text ports (143, 110) are not open: `_imap._tcp` and `_pop3._tcp` point at `.` to say so ([DNS.md](./DNS.md#srv-records-for-mail-clients)).

### App passwords

A mail client signs in with the mailbox address and an app password, one per device, so a lost phone is revoked without touching the others.

- `POST .../mailboxes/{mailbox_id}/app-passwords` with `{"label":"Pixel 9"}` and an `Idempotency-Key` returns the password once, in `secret`. It is 36 characters from `a-z` and `2-7` (180 bits from `crypto/rand`), so it can be typed from a screen. It cannot be shown again; a retry with the same idempotency key returns the same secret, sealed at rest until the key expires. A mailbox has at most 20 active app passwords (`429 QUOTA_EXCEEDED`); creates of one mailbox are serialized by a row lock, so the cap holds under concurrent requests.
- The core stores only an Argon2id hash in the PHC format (`$argon2id$v=19$m=19456,t=2,p=1$...`) and never logs or returns the password. List responses carry the label, `created_at`, `last_used_at` and `revoked_at`, never a hash.
- `concord-inbox` reads the active hashes of each mailbox from `InboxSyncService` (the inbox service token only) and sets them as the account's secrets in Stalwart, as `$app$<id>$<hash>`: Stalwart 0.11 verifies a secret with that prefix against the hash with the name as the application name, so IMAP and POP3 logins are checked by Stalwart without ever seeing the password. Stalwart's API does not list secrets, so the driver keeps a digest of the set in the principal's description and rewrites the secrets when the digest changes.
- Revoking marks the password revoked at once. It stops working for SMTP submission immediately (every login verifies the stored hash; nothing is cached) and for IMAP and POP3 at the next reconcile pass (`CONCORD_INBOX_RECONCILE_INTERVAL`).
- SMTP submission: `concord-smtp` accepts the mailbox address as the AUTH user name and the app password as the password, through the same lockout and per-key limits as an `smtp` key. The core accepts an app password for SMTP submission only: the session is a principal of kind `mailbox`, and every RPC except `AuthenticateMailbox` and `SubmitMessage` answers `401 UNAUTHENTICATED`, exactly as for an unknown key, so the REST API, MCP and `/v1/tools` cannot be used with it (IMAP and POP3 are checked by Stalwart). The login can only send as the mailbox or an alias of the same organization that targets it; the message then passes every policy gate as any other send ([SMTP.md §6](./SMTP.md#6-mailbox-users-imap-clients-and-webmail)). `last_used_at` is updated at most every five minutes; IMAP and POP3 logins are not tracked.
- Creating and revoking are audited (`inbox.app_password_create`, `inbox.app_password_revoke`). There is no MCP tool: an agent must never be able to mint a password for a mailbox.

## 4. Inbound pipeline

Every message arriving on port 25 goes through these steps before it is accepted. Rejections happen during the SMTP session, so Concord never accepts a message and bounces it later (no backscatter).

1. Connection checks: rate limits per source IP, DNSBL lookup, valid `HELO`, bare-`LF` rejection.
2. Recipient exists (mailbox, alias, or inbound route); otherwise `550 5.1.1`.
3. SPF, DKIM, ARC, and DMARC evaluation. `p=reject` is honoured; `p=quarantine` goes to Junk.
4. ClamAV scan of every attachment, plus magic-byte and archive-bomb checks. Infected mail is rejected (`554 5.7.1`). If the scanner is down, the reply is `451 4.3.0` and the sender retries.
5. Spam scoring (Stalwart filter: reputation, URIBL, Bayes per mailbox, header heuristics). Above the reject threshold → `550`; above the junk threshold → Junk folder.
6. Sieve rules (user and organization), then delivery to the mailbox or to an inbound route.
7. `concord-inbox` receives the hook, queues the message for search indexing under each mailbox it is delivered to, directly or through an alias (best effort, [§7](#7-search)), and updates usage counters.

Size limit: 25 MB by default. Quota exceeded: `452 4.2.2`, and the user and the organization admin are warned at 90%.

## 5. Inbound routes (mail to webhook)

Map a local-part pattern of an inbound-enabled domain to an HTTPS endpoint:

```json
POST /v1/domains/dom_…/inbound-routes
{"match_pattern":"reply+*","webhook_url":"https://app.acme.com/hooks/mail","strip_replies":true}
```

A pattern is a local part with at most one `*` wildcard (`support`, `reply+*`, `*`). When several match, the most specific wins (an exact local part before any wildcard, then the longest literal part). A domain has at most 100 routes. The URL must be `https`, at most 2048 characters, and resolve to a public address; it is checked when the route is created and again on every delivery. The response carries the route's signing secret (`whsec_…`) once; it is stored encrypted and only `concord-inbox` can read it back.

A recipient resolves in this order: an active mailbox, an alias, the most specific route, a mailbox or alias for the address without its `+tag`, then the catch-all alias; anything else is refused.

`concord-inbox` posts `email.inbound_parsed` (version `2026-12-01`) synchronously while the sending server waits at DATA: envelope and selected header fields, `text` and sanitized `html`, the reply with quoted history removed (`stripped_text`, when the route asks for it) and attachment metadata, with pre-signed download URLs valid for 15 minutes when attachment storage is configured (`CONCORD_INBOX_ATTACHMENTS=s3`), never the bytes inline. The request is signed like other webhooks (`X-Concord-Signature`, `X-Concord-Event-Id`, [API.md §5](./API.md#5-webhooks)); the event ID is derived from the message, so a retry carries the same ID and receivers can deduplicate. If the endpoint does not answer 2xx within `CONCORD_INBOX_ROUTE_TIMEOUT`, the message is deferred with `451 4.3.0` and the sending server retries, which is the retry schedule. Routed mail is not stored in a mailbox.

Parsing is bounded (nesting depth, part count, header and decoded sizes); a message past a bound is posted as far as it was read and flagged `truncated` (or `malformed`), never dropped silently.

### As built (Phase 4 core)

- Stalwart calls `concord-inbox` over its MTA hook (`/v1/inbox/mta-hook`, authenticated with `CONCORD_INBOX_HOOK_SECRET`, Bearer or Basic, with `CONCORD_INBOX_HOOK_SECRET_PREVIOUS` for rotation). Stalwart 0.11 does not call the hook at `RCPT`, so step 2 of §4 happens at `DATA` for route domains: unknown recipients are removed from the delivery, and a message for unknown recipients only gets `550 5.1.1` after the body was sent.
- ClamAV fails closed: scanner down → `451 4.3.0`. Infected mail is rejected (`554 5.7.1`) or, with `CONCORD_INBOX_VIRUS_ACTION=quarantine`, quarantined; infected mail is never posted to a route.
- DMARC and TLS-RPT reports sent to `CONCORD_INBOX_REPORT_DOMAINS` are forwarded to the core's `FeedbackIngestService` ([DELIVERABILITY.md §4.8](./DELIVERABILITY.md#48-dmarc-and-tls-rpt-reports)).
- Logs and metrics carry no address (only a digest prefix and the domain), subject, body, URL or secret. Alerts and runbooks: [inbox-reconcile.md](./runbooks/inbox-reconcile.md), [inbox-hook.md](./runbooks/inbox-hook.md).
- One binary, two roles (`CONCORD_INBOX_ROLE`): `hook` serves the MTA hook and `reconcile` runs the reconciler; `all` (the default, the compose overlay) runs both. Each role requires only its own settings. In a cluster `deploy/charts/concord-inbox` runs the hook as `concord-inbox` (two or more pods behind its Service, autoscaled) and the reconciler as `concord-inbox-reconciler`, a singleton: exactly one pod, replaced with `Recreate`, because two reconcilers race to create the same principal and report the lost race as an error. A restart only delays convergence; `ConcordInboxReconcileStalled` pages after 15 minutes.
- Secrets in OpenBao: `concord/shared/service-tokens` keys `inbox` (both roles and the core) and `reports` (the hook), `concord/shared/stalwart` keys `hook_secret` (the hook and Stalwart) and `admin_secret` (the reconciler and Stalwart). The hook accepts calls only from the mail nodes' subnet, where Stalwart runs with hostNetwork; the reconciler reaches Stalwart's management API there on 8443.
- The chart is in the app-of-apps and is enabled together with Stalwart (`enabled.concord-inbox` needs `enabled.stalwart`, and the app-of-apps refuses the reverse), since the reconciler has nothing to reconcile without it: today in dev only. ClamAV (`deploy/charts/clamav`) is enabled everywhere, for the core's attachment scanning too.
- Attachments: the cluster runs with `CONCORD_INBOX_ATTACHMENTS=none`, so route events carry attachment metadata without download URLs. The URLs are pre-signed for `CONCORD_INBOX_S3_ENDPOINT`, and the receivers are on the internet, so prod refuses an endpoint inside the cluster or a private network; s3 attachments need a public download host first.
- Not built yet: Stalwart in staging and production (it is deployed in dev; see below), a public attachment download host, the webmail PWA (the JMAP proxy is built, [§6](#the-jmap-proxy)), an Apple `.mobileconfig` profile, shared mailboxes, per-mailbox retention and the deletion grace period.

### Stalwart in the cluster

`deploy/charts/stalwart` runs Stalwart (0.11.8, pinned by digest) as the mail pool's StatefulSet in the `concord-mail` namespace, as [DEPLOYMENT.md §7](./DEPLOYMENT.md#7-mail-nodes-special-requirements) prescribes: `hostNetwork`, one pod per node of the `mail` pool (required anti-affinity, the `concord.io/mail` taint tolerated, a local-disk cache volume) and `OnDelete` updates rolled one node at a time by `concordctl ops roll`. It is wired in `deploy/gitops` as the `stalwart` entry of the app-of-apps, with `deploy/gitops/envs/<env>/stalwart.values.yaml`. Enabled in dev; staging and production have their values ready and keep it off until the checklist below is done.

- **Configuration** (`config.toml`, rendered by the chart; secrets only as environment variables and mounted files): PostgreSQL (database `stalwart` on `stalwart-db`, a CloudNativePG cluster apart from the tenant database, TLS verified against the internal CA), message blobs in SeaweedFS (bucket `stalwart-blobs`, HTTPS, its own identity), the built-in spam filter, ARC (verify, and seal with an Ed25519 key from OpenBao, selector `arc`), the MTA hook to `concord-inbox`, and Prometheus metrics. The compose stack uses the same keys against its dev backends, with a throwaway ARC key generated by a one-shot container; the config was validated by starting the pinned image against it.
- **Listeners**: 25, 993 and 995 on the node's addresses (hostNetwork; the Hetzner firewall opens only the mail ports), 443 for JMAP (not opened in the firewall; for `concord-api` only), and the management API (8443) and metrics (9090) bound to the node's private address (`status.hostIP`, the kubelet's node IP inside the nodes subnet). Cluster DNS stays available (`ClusterFirstWithHostNet`).
- **Network policy**: ingress 25, 993 and 995 from anywhere, 443 from `concord-api`, 8443 from the reconciler (and the nodes subnet, how it is addressed), 9090 from the scraper; egress only to cluster DNS, `concord-inbox` (hook), `concord-smtp` (relay), `stalwart-db` and SeaweedFS. Deviation to know: Cilium selects `hostNetwork` pods only with its host firewall, so the policy states and documents the intent but the ports are closed at the Hetzner firewall and by binding the management listeners to the private address. Enabling Cilium host policies for the mail pool is the follow-up that makes the policy itself enforce.
- **Outbound relay**: Stalwart sends nothing to the internet. Every non-local message goes to `concord-smtp`'s relay on 2525 ([SMTP.md §9](./SMTP.md#9-mailbox-relay-port-2525)). Stalwart 0.11 cannot present a client certificate to a relay host, so a TLS proxy container in the pod (`relay-tls-proxy`, socat, TLS 1.3) listens on the node's loopback and presents the client certificate; Stalwart relays to it in plain SMTP. The certificate is issued by cert-manager from the internal CA with the SPIFFE ID `spiffe://<mail.trustDomain>/ns/concord-mail/sa/stalwart` in its URI SAN. The app-of-apps takes that ID from `mail.trustDomain` in `deploy/gitops/apps/values.yaml` and passes it to both the Stalwart chart (the certificate) and `concord-smtp` (`relay.allowedClients`, with `relay.enabled` and `relay.allowedFrom` set to the nodes subnet), and gives the core its `CONCORD_RELAY_TOKEN`, so the two sides cannot disagree. The compose stack keeps relaying through the submission port with AUTH: mTLS there needs a dev CA, a client certificate and the proxy, which would only test the proxy.
- **Backups**: [OPERATIONS.md §3](./OPERATIONS.md#3-backup-restore--disaster-recovery) and [stalwart-backup.md](./runbooks/stalwart-backup.md). The database goes to a bucket through the Barman Cloud plugin; the blob bucket is copied every 15 minutes by a CronJob and restore-tested weekly. Dev has neither (no object storage there).
- **Observability**: Stalwart's own endpoint is scraped with Basic auth over TLS (PodMonitor `stalwart`); alerts in `deploy/observability/rules/alerts/concord-stalwart.yaml`: [stalwart-mx.md](./runbooks/stalwart-mx.md), [stalwart-queue.md](./runbooks/stalwart-queue.md), [stalwart-store.md](./runbooks/stalwart-store.md), [stalwart-backup.md](./runbooks/stalwart-backup.md). Metric names follow Stalwart's metrics reference and have not been checked against a running 0.11 endpoint.

**Enabling Stalwart in an environment** (staging, then production), in one pull request each, in this order: the mail nodes exist (`deploy/infra`, pool `mail`); `deploy/infra` applied the backup buckets; OpenBao holds the secrets of [OPERATIONS.md, Stalwart secrets](./OPERATIONS.md#stalwart-secrets), `concord/shared/service-tokens` `relay` and the SeaweedFS identities; the ARC public key is published from `deploy/dns` ([ARC key](./runbooks/stalwart-mx.md#arc-key)); then in `apps.yaml` set `enabled` for `stalwart`, `stalwart-db`, `plugin-barman-cloud` and `concord-inbox`, and add `stalwart-metrics.yaml` (as in `deploy/gitops/envs/dev/observability`) to the environment's observability overlay. `scripts/helm-lint.sh` renders everything enabled.

## 6. Webmail

- React PWA served from `app.concord.example`; installable; works offline for reading cached mail and queuing drafts.
- Talks JMAP through `concord-api`, which checks the session and the user's mailbox rights on every request ([the proxy](#the-jmap-proxy)).
- Message HTML is sanitized (allowlist) and rendered in a sandboxed iframe with no script execution. Remote images are blocked until the user allows them, and then loaded through the image proxy so the sender never sees the user's IP address.
- Warnings are shown for lookalike domains, display-name impersonation of people in the organization, failed DMARC, and `Reply-To` on a different domain.
- "Report spam" and "Not spam" train the mailbox's filter.

### The JMAP proxy

`concord-api` serves the proxy that the webmail (and any JMAP client) uses; it is built, the PWA is not. It is off unless `CONCORD_WEBMAIL_STALWART_URL` is set. The Mail Core stays the only authority: the proxy holds no mailbox state and decides nobody's rights (ADR-013).

| Endpoint | Behaviour |
| :--- | :--- |
| `GET /jmap/session` | The JMAP session of the signed-in mailbox (RFC 8620 section 2). Stalwart's session is rewritten: only the mailbox's own account (shared and group accounts are hidden until shared mailboxes are built), only the `core`, `mail` and `submission` capabilities, `apiUrl` and `downloadUrl` on this API host, and `maxCallsInRequest` and `maxSizeRequest` lowered to the proxy's. Stalwart's address never reaches the client. `GET /.well-known/jmap` redirects to it |
| `POST /jmap/api` | A JMAP request, forwarded to Stalwart as the mailbox (below) |
| `GET /jmap/download/{accountId}/{blobId}/{name}` | A blob of the mailbox, always as `Content-Disposition: attachment` and `application/octet-stream` with `nosniff`, whatever type the sender claimed, so mail content is never served as a page on the API origin. At most 64 MiB (Stalwart must send a length) |
| `POST /jmap/upload/{accountId}`, `GET /jmap/eventsource` | Answer `501`. Upload (so attachments of new drafts) and push are not built; clients poll `/changes` |

**Sign-in.** HTTP Basic with the mailbox address and one of its app passwords ([§3](#app-passwords)). The proxy asks the core, with the same mailbox bearer token `concord-smtp` uses (`CredentialService.AuthenticateMailbox`), whether that is an active mailbox's app password; the core's answer is the only thing that opens a mailbox. The principal it gets back is a mailbox principal, which every other core RPC refuses, so the same credential cannot reach the REST API. Revoking an app password stops it at the next core check: the proxy remembers a verified sign-in for 30 seconds (`WebmailOptions.AuthTTL`) so a polling client does not cost a password hash per request, so the delay is at most 30 seconds. The address is checked for shape before anything else (`a-z`, `0-9`, `.`, `_`, `+`, `-`, one `@`), so the master-user login `<address>%<master user>` cannot be bent by a `%` in the user name. A client address may have 30 password checks in a burst, then one every two seconds (`429`). A console session bound to a mailbox the user owns (so the webmail PWA need not hold an app password) needs a core RPC that does not exist yet: it is the follow-up that the PWA depends on.

**Acting as the mailbox.** The proxy logs in to Stalwart as `<address>%<master user>` with the master secret (`CONCORD_WEBMAIL_MASTER_USER`, `CONCORD_WEBMAIL_MASTER_SECRET`): a master user of its own, not the one of `concord-inbox`, so each can be rotated and revoked alone. The master credentials can open any account, so the proxy never forwards what it has not checked (`internal/webmail`, one place, fuzzed):

- only the account ID the session of the signed-in mailbox names may appear, as `accountId` of every call (and `fromAccountId` of `Email/copy`); another mailbox, another tenant's mailbox, a shared account, a missing or empty ID and back-references to account IDs (`#accountId`) are refused with `403 UNAUTHORIZED_SCOPE`;
- the request is rebuilt from what was checked rather than relayed byte for byte, so a body with a repeated key (`"accountId":"x","accountId":"y"`) that Go and Stalwart might read differently reaches Stalwart with one reading;
- at most 16 method calls and 256 KiB per request (`400` and `413`), an allowlist of capabilities (`core`, `mail`, `submission`) and of methods (`Core/echo`, `Blob/get`, `Mailbox/*`, `Thread/*`, `Email/*`, `SearchSnippet/get`, `Identity/get` and `/changes`, `EmailSubmission/*`); Sieve, `Identity/set` (identities come from the mailbox and its aliases), vacation responses and Stalwart extensions are refused until they are built;
- 30 seconds per call to Stalwart, 16 MiB per response, 20 requests a second per mailbox (burst 60, `429`) next to the per-address limit of the API.

Errors are `problem+json` as everywhere ([API.md](./API.md#errors)); an upstream failure is a generic `502 UNAVAILABLE` that names no host, and logs carry the route, status, request ID and a fixed cause code, never an address, a password, a body or Stalwart's text.

**Sending.** The proxy does not send and does not need to. `EmailSubmission/set` makes Stalwart queue the message, and Stalwart delivers nothing itself: every non-local message goes to `concord-smtp`'s relay on 2525 over mTLS ([SMTP.md §9](./SMTP.md#9-mailbox-relay-port-2525)). There the Mail Core resolves the envelope sender to an active mailbox, refuses a suspended organization, requires the `From:` header to be the mailbox or an alias that targets it, and runs every policy gate (`MessageService` intake, the same as for any send), so what a webmail user sends is limited, suppressed, scanned and audited like everything else. Doing it again in the proxy (fetching the message, calling `SubmitMessage`) would make two send paths to keep identical and would leave the message in Stalwart's queue as well. The proxy adds one guard in front: a created `EmailSubmission` whose `envelope.mailFrom` is not the mailbox is refused (`403`); the core would refuse it anyway. Messages relayed this way are recorded with the source `smtp` (the core cannot tell a webmail from an IMAP client at the relay), and the relay's counters (`concord_smtp_relay_messages_total`) and the Stalwart queue alerts are where a send problem shows ([stalwart-queue.md](./runbooks/stalwart-queue.md)). Not exercised against a live Stalwart yet: the proxy is tested against a fake JMAP server (session rewriting, every refusal, forwarding as the master-user login), and the relay path has its own tests.

Configuration (`concord-api`): `CONCORD_WEBMAIL_STALWART_URL` (Stalwart's JMAP base URL), `CONCORD_WEBMAIL_MASTER_USER`, `CONCORD_WEBMAIL_MASTER_SECRET` (at least 16 bytes), `CONCORD_WEBMAIL_PUBLIC_URL` (the origin clients reach the API at, `https` in production: app passwords travel in Basic authentication). All are required together. The Stalwart chart's `networkPolicy.jmapClients` already admits `concord-api`. Metrics: `concord_webmail_requests_total{endpoint,outcome}` and `concord_webmail_rejections_total{kind}`; alerts and the [runbook](./runbooks/webmail-proxy.md).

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

**Who searches.** The Mail Core serves search (`InboxService.SearchMail`, ADR-013), so authorization stays in the one place that owns tenant state. `concord-api` (`GET /v1/mail/search`) and the tool registry (`emails.search`, so MCP and the tool-calling endpoints too) are adapters that pass the caller's credential on. The core holds the search-only key and signs the tenant tokens; the adapters hold no search credential.

**Isolation.** A search covers one organization and the mailboxes the caller may read (at most 256), taken from the authenticated principal, never from the request: the core reads the principal's organization and lists its active mailboxes (a domain-bound credential: its domain's; an OAuth user: the mailboxes they own; the newest 256 when there are more), and requires the `mail:search` scope. A page cursor is bound to the organization and the canonical query, so it cannot be replayed against another query or tenant. Each search is sent with a tenant token signed in process by a search-only key and valid for one minute; its search rule is `org_id = … AND mailbox_id IN […]`, and Meilisearch adds it to every query, so even a request whose filter were fully attacker-controlled could not read outside it (proved against a real Meilisearch by `TestTenantTokenCannotBeWidened`). The same scope is also put in front of every compiled filter, and hits outside it are dropped. The indexing services hold a separate key limited to the index's documents, settings and tasks; neither key can manage keys, and the master key is never given to a Concord service ([THREAT_MODEL.md T43](./THREAT_MODEL.md)). Tests: `internal/core/inbox/search_test.go` (organization A never finds organization B's message, with the same words and with queries that name the other organization's fields), `internal/core/rpc` (over the wire) and `internal/httpapi`.

**The API.** `GET /v1/mail/search?q=<query>&limit=<1-100>&cursor=<cursor>` (scope `mail:search`) returns `{"data": [hit…], "next_cursor": …, "estimated_total": n}`; a hit is the mailbox and message IDs, thread, folder, sender, subject, receive time, flags and size, never the body. A malformed query is `400 INVALID_ARGUMENT` (`application/problem+json`, `field` `query`, `detail` naming the problem and its position); a search backend that is down, or a deployment without one (`CONCORD_SEARCH_DRIVER=none`), is `503 UNAVAILABLE`. Paging reaches the first 1,000 results (refine the query to go deeper), and a cursor is valid only for the query that produced it. The usual per-credential rate limit applies ([API.md §2](./API.md#2-conventions)). The `message_id` is the one the message was indexed under (a digest of the raw message), not yet a JMAP ID.

**What is indexed.** One document per message per mailbox, with an ID derived from organization, mailbox and message IDs (so retries are idempotent). The message ID is the same whether the hook sees the message on delivery or reindex reads it back from Stalwart: a digest of the normalised `Message-ID` header (angle brackets kept, local part as written, domain lower-cased), or, when it is missing or malformed, of the headers without those added in transit or by the store (`Received`, `Return-Path`, `Delivered-To`, `X-Original-To`, `Authentication-Results`, `ARC-*`, `DKIM-Signature`, `X-Spam-*`, `X-Stalwart-*`, `X-Concord-*`) and of the body, with line endings normalised. Two different messages with the same `Message-ID` in one mailbox are therefore one document, as a mail client threading by `Message-ID` would treat them. Each document holds: sender and recipients (at most 100), subject (1 KiB), the first 64 KiB of clean body text (ADR-006), attachment extensions (32), keywords (32), flags, folder role, size and date, plus derived word and domain lists for the filters. The body text is searchable but never returned: hits carry the reference, subject, sender, date, folder and flags only. Values over a cap are cut at a character boundary; identifiers outside `[A-Za-z0-9._:-]{1,128}` are refused.

**Indexing.** At the `DATA` stage of the MTA hook, `concord-inbox` learns from the core which mailbox each local recipient delivers to (`ResolveRecipient` returns the mailbox ID) and queues the message once per mailbox, each under its own organization: sender, To and Cc recipients, subject, the plain text of the body, attachment extensions, size and receive time, unread, in the inbox. Route, alias and report recipients, unknown recipients and infected messages are not indexed (alias deliveries are not indexed yet). The message ID is a digest of the raw message, so a retried hook call addresses the same document. An HTML-only message is indexed by its headers only.

Indexing is best effort and never holds up delivery: queuing never blocks, so the verdict does not wait for Meilisearch, and nothing that goes wrong afterwards changes it. A bounded queue (`CONCORD_INBOX_INDEX_QUEUE_SIZE`, 1,024) is drained by a few workers (`CONCORD_INBOX_INDEX_WORKERS`) into a micro-batching indexer: a batch is written when it reaches 500 operations or 250 ms after its first one, operations on the same message coalesce, and transient errors are retried with capped exponential backoff (five attempts; writes are idempotent). A message that still cannot be indexed (the backend refuses it, or stays down past `CONCORD_INBOX_INDEX_TIMEOUT`) or that finds the queue full is counted in `concord_inbox_search_documents_total{outcome="failed"|"dropped"}` and logged without any content; the mail is delivered all the same, and IMAP `SEARCH` still finds it. Messages are searchable about one second after delivery. The index settings (searchable, filterable and sortable attributes, ranking rules) are applied at start, retried while Meilisearch is unreachable. On shutdown the queue is drained before the indexer stops. The hook runs before Stalwart files the message, so a message Stalwart later refuses (for example over quota) can stay in the index until its mailbox is purged. `CONCORD_SEARCH_DRIVER=none` turns indexing, erasing and search off. IMAP `SEARCH` is answered by Stalwart directly and keeps working if Meilisearch is down.

**Aliases.** A message sent to an alias (or the catch-all, or an alias with a `+tag`) is indexed under the mailboxes the alias delivers to, like a direct delivery. The core resolves the alias for the hook (`ResolveRecipient` returns `alias_mailbox_ids`): the alias's targets that are active mailboxes of the organization on a domain with inbound mail, which are the members Stalwart delivers to. A message to an alias with several targets is one document per target mailbox: the ID derives from the organization, mailbox and message, so the documents never collide, and a mailbox reached both directly and through an alias, or through two aliases, holds the message once. An alias or catch-all with no active target delivers to nowhere and indexes nothing, and neither does an unknown address.

**Erase on deletion.** The core owns the deletion and concord-inbox owns the index, so the signal is the one the reconciler already acts on: a mailbox that is no longer in the core's desired state. Deleting a mailbox, or an organization (all its mailboxes, once its domains are gone), makes its accounts disappear from the desired state; the reconciler first turns such an account into an inert tombstone (login disabled, all secrets and addresses removed, so it can neither be logged into over IMAP or POP3 nor receive mail, and the next pass removes it from alias lists; the description keeps `org=` and gains `pending-erase`), then erases the mailbox's documents from the index (a delete-by-filter on `org_id` and `mailbox_id`, so another organization's documents can never match, returning once Meilisearch has applied it). The tombstone is the durable record that an erase is owed: if the erase fails it stays, inert, and the next pass retries it with a growing delay (15 s to 15 min), until it succeeds. An erase is idempotent, and an index that does not exist yet has nothing to erase. The organization of an account is stored in its description in Stalwart (`org=`), because the core no longer knows the mailbox; an account stored before that was added is updated by the first pass, and one deleted before then is deleted without an erase (`outcome="unscoped"`; erase it with `search-erase`). `concord_inbox_search_erases_total{outcome="erased"|"failed"|"unscoped"}` counts them; `ConcordInboxSearchEraseFailing` fires when erases keep failing ([runbook](./runbooks/search.md#erase-failing)). The reconciler needs the same index key as the hook. Without search (`CONCORD_SEARCH_DRIVER=none`) the reconciler erases nothing and deletes as before. For an organization erasure request, `concord-inbox search-erase --org <org> [--mailbox <mailbox>]` erases by filter, retrying, and succeeds without doing anything when search is off.

**Reindex.** `concord-inbox reindex --org <org> [--mailbox <mailbox>] [--replace] [--rate n] [--after <mailbox>]` rebuilds the documents of an organization or one mailbox from the mail Stalwart stores. It is a command of the concord-inbox binary rather than of `concordctl` because it needs what only concord-inbox holds (the index key, the inbox service token to list the organization's mailboxes, Stalwart's address); it is run as a one-off Job. The mail is read through the `mailread.Reader` port, whose driver reads over JMAP as the mailbox through Stalwart's master user (`CONCORD_STALWART_MASTER_USER`, `CONCORD_STALWART_MASTER_SECRET`); tests use an in-memory reader. It is idempotent (documents are upserted under the ID derived from the message), rate limited (`--rate`, messages a second), scoped (only the named organization's mailboxes are listed, read and written), resumable (mailboxes are visited in ID order and the run reports the last one done: `--after`) and safe next to live indexing (it reads only mail received before it started, and a document written by the hook for the same message is the same document, whatever headers Stalwart added since, see below). A mailbox that fails is reported and the run goes on; the exit code is non-zero. With `CONCORD_SEARCH_DRIVER=none` it refuses with a clear message. The procedure is in the [runbook](./runbooks/search.md#rebuild-the-index). The JMAP reader has been tested against the specification with a fake server, not yet against a running Stalwart. `--replace` erases each mailbox before rebuilding it, to also drop documents of messages Stalwart no longer holds (refused after the hook, deleted); it is not needed to avoid duplicates.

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

`concordctl mailbox import` copies mail over IMAP from Google Workspace, Microsoft 365, or any IMAP server. Step-by-step instructions with the Gmail and Microsoft 365 notes are in [MAILBOX_IMPORT.md](./MAILBOX_IMPORT.md).

1. Create the mailboxes in Concord, create an app password for each ([§3](#app-passwords)) and lower the TTL of the old MX records.
2. Run a first pass while the old provider is still receiving (folders, flags, and dates are preserved; the import is resumable and rate-limited to the source's limits).
3. Switch MX to Concord.
4. Run the same command again as a final pass to copy what arrived in between. It continues after the last copied message of each folder, so nothing is duplicated.

### Importing a mailbox

```text
concordctl mailbox import --source-host imap.gmail.com --source-user ana@old.example.org \
  --dest-host imap.concord.example --dest-user ana@example.org [--dry-run] [--rate 5] [--max-bytes-per-sec N]
```

- **Transport.** The package `internal/mailimport` holds the policy (folder mapping, state, dedupe, pacing, backoff, report) behind a `Source` and a `Destination` port; `internal/mailimport/imapdriver` implements them with `github.com/emersion/go-imap/v2` (MIT). Both sides use implicit TLS (993) with certificate verification and TLS 1.2 or later; there is no STARTTLS and no plaintext, except `--insecure-dev` to localhost for development. The destination is the mailbox's own IMAP endpoint, signed in with the mailbox address and an app password, so the mail is stored by Stalwart exactly as a mail client would store it (IMAP `APPEND`, with the flags and the internal date).
- **Credentials.** Never on the command line. Per account: a password file (mode 0600 enforced), then `CONCORD_IMPORT_SOURCE_PASSWORD` / `CONCORD_IMPORT_DEST_PASSWORD`, then a terminal prompt. They are held in memory only and appear in no output or error. The source login is IMAP `LOGIN`: it needs an app password or an account password. SASL XOAUTH2 for the source is not built; a Microsoft 365 tenant that has disabled basic authentication cannot be read until it is.
- **Folders.** Matched by SPECIAL-USE (`\Sent`, `\Drafts`, `\Trash`, `\Junk`, `\Archive`, `\All`), then by name (`[Gmail]/...`, `Sent Items`, `Deleted Items`, `Junk Email`, `INBOX.Sent`, ...), onto the Concord folder with the same role, or a created `Sent`, `Drafts`, `Trash`, `Junk` or `Archive`. Other folders keep their name. INBOX comes first and Gmail's All Mail last.
- **Gmail labels.** A Gmail account is recognised by its `[Gmail]` or `[Google Mail]` folders or an `\All` folder. By default a message is imported once, into its first folder in the order above, matched across labels by `Message-ID` (a digest is kept in the state file); All Mail becomes Archive and receives only what no label imported. `--gmail-labels=copy` imports a message into every label folder. Starred and Important are not imported (the star is the `\Flagged` flag). A message without a `Message-ID` cannot be matched and is copied per folder.
- **Flags and dates.** `\Seen`, `\Flagged`, `\Answered` and `\Draft` and the INTERNALDATE are preserved. `\Deleted`, `\Recent` and keywords are not copied.
- **Resume.** The state file (`--state`, default `<user config dir>/concord/mailbox-import-state.json`, mode 0600 in a 0700 directory, replaced atomically after every message) holds, per source host, user and folder: the UIDVALIDITY, the last handled UID, the UIDs that failed (retried at the next run) and a flag for a folder being re-checked. A restart continues after the last UID, and the first message after the saved position is looked up in the destination first, because a crash between the `APPEND` and the save may have stored it. If the source reports another UIDVALIDITY, the folder restarts from UID 0 and every message is looked up in the destination folder by `Message-ID` (IMAP `SEARCH HEADER`) before it is appended; the flag stays set until the folder completes, so an interrupted restart still dedupes. After a lost connection the importer checks the same way before it repeats an `APPEND`.
- **Limits.** `--rate` (messages per second, default 5) and `--max-bytes-per-sec` pace the copy with one limiter each; messages are copied one at a time per mailbox. A `BYE`, a lost connection, `[THROTTLED]`, `[UNAVAILABLE]`, `[INUSE]` and a `NO` that mentions bandwidth, throttling, rate limits, "too many" connections or temporary unavailability (Google and Microsoft wording) are retried after 2 s, doubling to 5 minutes, six tries; then the run stops with the state saved. Other `NO` answers fail only that message.
- **Size cap.** Messages above `--max-message-bytes` (default 25 MiB, the default of `CONCORD_INBOX_MAX_MESSAGE_BYTES`) are skipped without being downloaded and listed in the report; the cap is checked again on the downloaded size.
- **Report.** Per folder: copied, duplicates, too large and failed, each oversize and failed message by UID, and totals. `--dry-run` connects to the source only and prints folders, their destination and message counts. Exit code 0 when nothing failed (skipped messages are not failures), 1 when a message or folder failed or the run stopped, 2 for a usage error.
- **Inbound policy.** Imported mail does not pass the inbound pipeline of [§4](#4-inbound-pipeline): it is appended over IMAP, so there is no SPF, DKIM or DMARC check, no ClamAV scan, no spam scoring, no Sieve and no search indexing by the MTA hook. Skipping authentication and spam scoring is intended for mail that was delivered long ago. ClamAV is a gap: the core exposes no scan RPC (the scanner is called only by `concord-inbox` for mail arriving on port 25), and the importer must not reach `clamd` itself or bypass the core, so imported attachments are not scanned. Follow-up: a core RPC that scans a message with the same verdicts as the inbound hook (`INBOX_VIRUS_ACTION`), called by the importer so infected messages are skipped with a report line; until it exists, import only mailboxes you trust. Search indexing of imported mail waits for the search reindex ([§7](#7-search)).

## 9. Retention and deletion

Trash and Junk are purged after 30 days. Organization admins can set a retention policy per mailbox. A deleted mailbox is recoverable for 30 days, then purged from PostgreSQL, blob storage, and the search index. See [COMPLIANCE.md §3](./COMPLIANCE.md#3-data-retention-schedule).

### Mailbox retention, erase and export

The core owns the policy and the requests; `concord-inbox` carries them out ([ADR-013](./adr/ADR-013-separated-mail-core-and-api-first-contracts.md)). Each mailbox has `retention_days` (0 keeps its mail, at most 3650; set with `PATCH /v1/domains/{id}/mailboxes/{mailbox_id}`). Customers file an erase or an export with `POST /v1/domains/{id}/mailboxes/{mailbox_id}/data-requests` (`{"kind":"erase"}` or `{"kind":"export"}`, scope `inbox:write`) and poll `GET .../data-requests/{request_id}` ([API.md](./API.md)). Requests live in `mailbox_data_requests`; at most one request per mailbox and kind is pending, and asking again returns it.

The mailbox lifecycle loop runs inside the reconcile role of `concord-inbox` (a singleton) when `CONCORD_INBOX_LIFECYCLE=true`; it is off by default because it destroys mail. Every `CONCORD_INBOX_LIFECYCLE_INTERVAL` (10 minutes) it pages the shard's domains and, per domain:

1. reads the work the core lists (`InboxSyncService.ListDomainMailboxDataWork`: pending requests, and exports whose link has expired);
2. **erase**: destroys every message of the mailbox in Stalwart (JMAP `Email/set` destroy, batches of `CONCORD_INBOX_LIFECYCLE_BATCH_SIZE`), then removes the mailbox's documents from the search index, then reports `completed` with the number of messages. The mailbox, its address, aliases and settings stay;
3. **export**: reads every message over JMAP (no password: it logs in as `<address>%<master user>`), writes them as an mboxrd file in a temporary file, uploads it to the export bucket and reports the signed download URL, the size and the expiry (24 hours). A message above the reader's cap (25 MiB) or a file above `CONCORD_INBOX_EXPORT_MAX_BYTES` fails the request with `export_failed`: a partial export is never handed out. A mailbox without an account fails with `mailbox_missing`;
4. **expiry**: deletes the file of an export whose link has expired and reports `expired`; the core stops returning the link as soon as it expires, even before the file is deleted;
5. **retention purge**: for every mailbox with `retention_days > 0`, destroys the messages received more than that many days ago (oldest first, at most 50 batches per mailbox and pass, so one large mailbox cannot starve the others), then removes the same documents from the index (`EraseMailboxBefore`, one index call per mailbox until a pass destroys something again, so an idle shard costs the index nothing).

Mail is destroyed before the index is erased, and a request is reported only after both: a crash or a failure at any step leaves the request pending, and the next pass finishes it (every step is idempotent). The loop acts only on what the core lists, never on its own judgement, and never exposes mail through the tool registry: erase and export are REST and SDK operations behind `inbox:write`, audited with the requesting principal (`inbox.mailbox_erase_request`, `inbox.mailbox_export_request`) and, when concord-inbox finishes, with the platform as the actor (`inbox.mailbox_erase_done`, `inbox.mailbox_export_done`, `inbox.mailbox_export_expired`, `inbox.mailbox_data_failed`). The download link is a bearer credential: it is stored in the request row, returned only to the tenant that asked and never logged. A domain-bound credential can only touch mailboxes of its own domain.

Configuration (`concord-inbox-reconciler`): `CONCORD_INBOX_LIFECYCLE`, `CONCORD_INBOX_LIFECYCLE_INTERVAL`, `CONCORD_INBOX_LIFECYCLE_BATCH_SIZE`, `CONCORD_STALWART_MASTER_USER` and `CONCORD_STALWART_MASTER_SECRET` (Stalwart's master user, required), `CONCORD_INBOX_EXPORTS` (`none` fails exports with `export_failed`, or `s3`), `CONCORD_INBOX_EXPORT_S3_BUCKET`, `CONCORD_INBOX_EXPORT_MAX_BYTES`, and the endpoint, region and addressing of `CONCORD_INBOX_S3_*`. In prod the S3 endpoint must be reachable from the internet, because the links are signed for it. A bucket lifecycle rule that expires `exports/` after two days is the backstop for a file the loop did not delete. Metrics: `concord_inbox_retention_purged_messages_total`, `concord_inbox_lifecycle_requests_total`, `concord_inbox_lifecycle_errors_total`, `concord_inbox_lifecycle_lag_seconds`; alerts and the runbook: [inbox-lifecycle.md](./runbooks/inbox-lifecycle.md).
