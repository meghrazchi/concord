# Deliverability & Anti-Spam Guide — "Never Land in Spam, Never Send Spam, Never Receive Spam"

> Decisions: [ADR-008](./adr/ADR-008-zero-spam-4-tier-reputation-and-cloudflare.md) · [ADR-011](./adr/ADR-011-email-security-protocols-and-content-defense.md) · [ADR-023](./adr/ADR-023-deliverability-policy-as-code.md) · Related: [DNS.md](./DNS.md)

Spam protection has three directions, and Concord automates all three:

1. **Our mail must reach the inbox** (authentication, infrastructure, reputation, content).
2. **Our platform must never be used to send spam** (abuse prevention, tenant containment).
3. **Our users' inboxes must stay clean** (inbound filtering).

---

## 1. Mailbox-provider requirements (enforced by construction)

Gmail, Yahoo, and Outlook.com bulk-sender rules (≥ 5,000 messages/day to their users), applied to **every** Concord sender regardless of volume:

| Requirement | How Concord enforces it | Where |
| :--- | :--- | :--- |
| SPF pass | `include:spf.concord.example` + aligned custom return-path (`bounce.<domain>`) | DNS plan, policy gate |
| DKIM pass, aligned with `From:` | Dual RSA-2048 + Ed25519 signing with `d=<customer domain>` | KumoMTA, policy gate |
| DMARC record published | Domain cannot become `active` without one; automated graduation path to `p=reject` | `concord-dns` |
| Valid forward/reverse DNS | PTR ↔ A ↔ EHLO for every egress IP, audited every 30 min | OpenTofu + `deliverability.yml` |
| TLS for transmission | Opportunistic TLS 1.3 outbound; MTA-STS + DANE honored | KumoMTA + Unbound |
| One-click unsubscribe (bulk/marketing) | `List-Unsubscribe` + `List-Unsubscribe-Post: List-Unsubscribe=One-Click` mandatory on marketing stream, added and DKIM-signed by the core per recipient when the caller has none; processed synchronously by the edge (§4.7) | Policy gate + `internal/core/unsubscribe` + edge role |
| Spam rate < 0.3% (target < 0.1%) | Circuit breaker at 0.08% complaints per domain (5 min rolling + 24 h) | Valkey breakers |
| RFC 5322-compliant messages | Core MIME builder; caller headers sanitized | `internal/core/message` |
| No impersonation of Gmail `From:` | `From:` must be a verified domain owned by the tenant | Policy gate |

---

## 2. Outbound: pre-send policy gates (blocking)

Evaluated by `internal/core/policy` on **every** message from every path (REST, SMTP, webmail relay, MCP, scheduler). A failing gate returns a typed reason code (shown to the user, the MCP agent, or the SMTP client as an enhanced status code).

| # | Gate | Reason code | SMTP mapping |
| :--- | :--- | :--- | :--- |
| 1 | Credential valid, scope includes stream | `UNAUTHORIZED_SCOPE` | `535 5.7.8` / `550 5.7.1` |
| 2 | Sending domain `active` (SPF/DKIM/DMARC verified); a `degraded_dns` domain unless its last check found a DKIM or return-path record missing or wrong (sent with a `domain_dns_degraded` warning; a temporary lookup error does not refuse) | `DOMAIN_NOT_VERIFIED` | `550 5.7.1` |
| 3 | `From:` domain == DKIM `d=` (alignment) and owned by org | `DOMAIN_NOT_ALIGNED` | `550 5.7.1` |
| 4 | Recipient syntax, IDN normalization, MX exists (cached) | `INVALID_RECIPIENT` | `550 5.1.3` |
| 5 | Suppression (global hard bounce, complaint, unsubscribe, tenant list) | `SUPPRESSED` | `550 5.7.1` (per-RCPT) |
| 6 | Quota and rate limits (credential, org, domain, warmup cap per pool and ISP family, §4.2) | `QUOTA_EXCEEDED` / `RATE_LIMITED` | `451 4.7.1` |
| 7 | Circuit breakers closed for the organization's stream, the domain's stream and the volume hold; half-open subjects limited to a reduced hourly rate (§4.7) | `SENDING_PAUSED` | `451 4.7.1` |
| 8 | Attachments clean (ClamAV + magic bytes + bomb checks) | `MALWARE_DETECTED` | `554 5.7.1` |
| 9 | Content lint score below the tier's reject score (§3) | `CONTENT_REJECTED` | `550 5.7.1` |
| 10 | Marketing only: unsubscribe headers, physical address, consent provenance | `COMPLIANCE_MISSING` | `550 5.7.1` |
| 11 | Probation tenants, when `CONCORD_CONTENT_SCORER_DRIVER=rspamd`: Rspamd score < 5 (§3.3; fails closed with `UNAVAILABLE`). URL reputation (Spamhaus DBL, Safe Browsing) is not built yet | `SPAM_SCORE_TOO_HIGH` | `550 5.7.1` |

## 3. Content rules (policy v2)

Every outbound message passes a built-in, deterministic content lint (`internal/core/policy/contentlint`, pure Go, no network). Each rule has a stable code, a weight and a fix; the **score** is the sum of the weights of the rules that fire (a rule counts once however often it fires). Codes are part of the public API: `CONTENT_REJECTED` problems list them in `content_rules` and never echo the content.

| Rule | Weight | Finds | Fix |
| :--- | ---: | :--- | :--- |
| `DANGEROUS_ATTACHMENT` | 10 | An attachment is an executable, script or macro-enabled Office file. | Remove the attachment and link to the file on your own site instead; send documents as PDF or macro-free Office files. |
| `DANGEROUS_URL_SCHEME` | 5 | A link or image uses a javascript:, vbscript: or data: URL. | Use only https:// (or mailto:) links; mail clients block script URLs and filters treat them as phishing. |
| `HTML_SCRIPT` | 5 | The HTML contains a script element or an event-handler attribute (onclick, onload, ...). | Remove scripts and on* attributes: no mail client runs them and filters treat them as an attack. |
| `LINK_DOMAIN_MISMATCH` | 4 | A link's visible text shows a different domain than the address it opens. | Make the link text match the link target, or use descriptive text instead of a web address. |
| `FROM_NAME_SPOOF` | 4 | The From display name contains an e-mail address on another domain than the sender. | Use a plain name (for example "Acme Billing") as the display name, never an address. |
| `MIXED_SCRIPT_DOMAIN` | 4 | A link domain mixes writing systems (for example Latin and Cyrillic look-alike letters). | Link only to your own domains, written in a single script. |
| `URL_SHORTENER` | 3 | A link goes through a public URL shortener. | Link directly to the destination, or use a tracking domain of your own (links.&lt;your domain&gt;). |
| `IP_LITERAL_URL` | 3 | A link points to a raw IP address instead of a domain. | Link to a domain name you own. |
| `HTML_FORM` | 3 | The HTML contains a form or form controls. | Remove the form and link to a page on your site where the recipient can fill it in. |
| `HTML_EMBED` | 3 | The HTML embeds an iframe, frame, object, embed or applet. | Remove embedded content; link to it instead. |
| `HIDDEN_LINK` | 3 | A link sits inside content hidden with CSS (display:none, visibility:hidden, zero size or opacity). | Remove hidden links; every link must be visible to the reader. |
| `IMAGE_ONLY` | 3 | The HTML is (almost) only images, with very little text. | Add the message as real text next to the images; filters cannot read text inside images. |
| `CONTENT_TOO_COMPLEX` | 3 | Part of the message exceeds the lint's limits (parts, nesting, size or links) and could not be checked. | Simplify the message: fewer MIME parts, less nesting, less HTML and fewer links. |
| `HTML_NO_TEXT_PART` | 2 | The HTML message has no text/plain alternative. | Add a text/plain part (multipart/alternative); the REST API and MCP tools generate one when text is empty. |
| `ZERO_WIDTH_TEXT` | 2 | The subject or text contains invisible zero-width characters. | Remove zero-width characters; filters treat them as obfuscation. |
| `TRACKING_PIXEL_ONLY` | 2 | The HTML body contains nothing but a tracking pixel. | Add real content to the message. |
| `MIME_MALFORMED` | 2 | The MIME structure of the message cannot be parsed. | Build the message with a standard MIME library (multipart boundaries, Content-Type and Content-Transfer-Encoding). |
| `SUBJECT_ALL_CAPS` | 1.5 | The subject is written mostly in capital letters. | Write the subject in sentence case. |
| `HTML_TOO_LARGE` | 1 | An HTML part is larger than 102 KB; Gmail clips it and hides the rest. | Shrink the HTML below 102 KB: inline less CSS, remove comments and unused markup. |
| `SUBJECT_EXCLAMATION` | 1 | The subject repeats exclamation marks. | Use at most one exclamation mark in the subject. |
| `LOW_TEXT_IMAGE_RATIO` | 1 | The HTML has little text for the number of images it shows. | Add more text, or use fewer images. |
| `MISSING_DATE` | 1 | The message has no Date header. | Add a Date header (RFC 5322); the REST API adds one automatically. |
| `DATE_INVALID` | 1 | The Date header cannot be parsed or is more than a day away from now. | Set the Date header to the current time in RFC 5322 format. |
| `MISSING_MESSAGE_ID` | 1 | The message has no Message-ID header. | Add a Message-ID header on your sending domain; the REST API adds one automatically. |
| `MESSAGE_ID_MISMATCH` | 0.5 | The Message-ID is malformed or not on the sending domain. | Generate Message-IDs as <unique@your sending domain>. |
| `IMAGE_NO_ALT` | 0.5 | An image has no alt text. | Give every image an alt attribute describing it. |

### 3.1 Thresholds by trust tier

| Score | `probation` | `verified`, `enterprise_dedicated` |
| :--- | :--- | :--- |
| below `CONCORD_CONTENT_WARN_SCORE` (3) | sent | sent |
| warn score up to below the reject score | sent from the probation pool with the `content_lint` warning | sent with the `content_lint` warning, rules logged |
| from `CONCORD_CONTENT_REJECT_SCORE` (5) | refused, `CONTENT_REJECTED` | sent with the `content_lint` warning |
| from `CONCORD_CONTENT_REJECT_SCORE_ESTABLISHED` (10) | refused | refused, `CONTENT_REJECTED` |

Probation mail always leaves from the probation pool (§4.1), so a warned probation message never reaches the shared `tx` or `mkt` pools; refusing every warn-band message would block ordinary first sends, so ADR-023's stricter treatment of probation is the lower reject score. A weight of 10 (`DANGEROUS_ATTACHMENT`) refuses on every tier, 5 refuses on probation only, 3 warns.

**Sandbox.** Messages sent with a `concord_test_` key pass the same gates with the same thresholds, so a sandbox send predicts the live result. The lint runs before the malware scan and the limiters, so a refused message never uses quota.

### 3.2 Bounds

The lint parses at most 100 MIME parts, 8 levels of nesting, 2 MiB of HTML and 1 MiB of text per part, 200,000 HTML tokens, 256 levels of elements and 2,000 links; beyond a bound it stops and reports `CONTENT_TOO_COMPLEX` instead of failing open. A malformed message is a finding (`MIME_MALFORMED`), never an error. A 50 KB message takes about 1 ms (`BenchmarkLint`; budget p99 < 5 ms), the parser is fuzzed (`FuzzLint`, `FuzzHTML`).

### 3.3 External spam score (optional)

With `CONCORD_CONTENT_SCORER_DRIVER=rspamd` the core also asks Rspamd (`/checkv2`, `CONCORD_RSPAMD_URL`) for a score after the malware scan (gate `spam_score`). Off by default. Probation mail at or above `CONCORD_SPAM_REJECT_SCORE` (5) is refused with `SPAM_SCORE_TOO_HIGH`, from `CONCORD_SPAM_WARN_SCORE` (3) it is warned (`spam_score`). For probation the gate fails closed: when Rspamd is unreachable or its circuit breaker is open, the message is refused with `UNAVAILABLE` (retry). With `CONCORD_SPAM_SCORE_ALL_TIERS=true` established tenants are scored too, but only warned, and while Rspamd is unavailable they are sent on the built-in lint alone with the `spam_score_unavailable` warning. Calls are bounded by `CONCORD_RSPAMD_TIMEOUT` (2 s) and the message size; after 5 consecutive failures the driver fails fast for 30 s.

### 3.4 Checking a draft

`POST /v1/messages/lint`, `MessageService.LintMessage`, the MCP tool `messages.lint` and `Client.Lint` return the score, the verdict the send would get and every finding with its fix, without sending ([API.md §3](./API.md#3-sending)).

### 3.5 Metrics

`concord_content_lint_findings_total{rule}`, `concord_content_lint_verdicts_total{verdict,tier}`, `concord_content_spam_verdicts_total{verdict,tier}` and `concord_content_lint_duration_seconds`, with no organization label. Only sends are counted, not lint requests.

Tracking domains must be the customer's own CNAME (`links.<domain>`), never a shared domain ([§4.10](#410-click-and-open-tracking-opt-in)).

---

## 4. Reputation architecture

### 4.1 IP pools ([ADR-008](./adr/ADR-008-zero-spam-4-tier-reputation-and-cloudflare.md))

| Pool | Who | Notes |
| :--- | :--- | :--- |
| `probation` | New tenants, first 30 days or until 10k clean sends | Low caps, strict content scoring |
| `tx` | Verified transactional | Never shares IPs with marketing |
| `mkt` | Verified marketing | Per-ISP shaping, list hygiene enforced |
| `ded_<org>` | Enterprise dedicated IPs | Automated warmup |

### 4.2 Automated warmup (no operator spreadsheets)

**Inventory.** The egress IPs are declared in one file kept in Git: the Helm value `egressInventory` of `concord-core` (shape: [`deploy/kumomta/egress-inventory.json`](../deploy/kumomta/egress-inventory.json)), mounted as `CONCORD_EGRESS_INVENTORY_FILE`. Each IP has an address, a pool (`probation`, `tx`, `mkt`, `ded_<org id>`), a hostname (PTR = A = EHLO, also the KumoMTA source name) and a status: `warming` (the default), `active` (already warm), `paused`, `draining`, `quarantined` or `retired`. The file may override the schedule (`daily_caps`, up to 120 non-decreasing stages). The Mail Core syncs it into the platform table `egress_ips` (migration `00017`, reachable only through `SECURITY DEFINER` functions owned by `concord_platform`): new IPs start warming today, IPs missing from the file are retired, a resumed IP continues at the stage it reached, and an IP the blocklist watchdog quarantined stays quarantined (§4.9). The sync runs in the reputation loop and retries until it succeeds; until then the warmup gate fails closed (`UNAVAILABLE`), so mail never reaches an IP the store does not know as cold. Production with the KumoMTA transport refuses to start without the file. Nobody edits the table by hand: change the file, and the rollout (a checksum annotation) syncs it.

**Schedule.** The default is 25 stages: 50, 100, 200, 300, 500, 750, 1,000, 1,500, 2,000, 3,000, 4,000, 5,000, 7,500, 10,000, 15,000, 20,000, 25,000, 30,000, 40,000, 50,000, 60,000, 70,000, 80,000, 90,000 and 100,000 messages per day, per IP and ISP family (`gmail`, `microsoft`, `yahoo`, `icloud`, `other`; business domains hosted by a provider count as `other` unless listed). A clean run takes 25 days; holds stretch it to the usual 30 or more.

**Daily decision.** Once a UTC day, the Mail Core judges every warming IP on its pool's outcomes of the previous day (KumoMTA delivery results, the same counters as the breakers):

| Previous day | Verdict |
| :--- | :--- |
| Hard-bounce rate above 4% or complaint rate above 0.08% (the breaker trip thresholds) | `back_off`: one stage down |
| Hard bounces at or above 2%, complaints at or above 0.05%, deferrals at or above 5%, or fewer than 100 final outcomes | `hold` |
| Otherwise | `advance`: one stage up; after the last stage the IP becomes `active` |

Every replica may decide; the store records each IP's day once. Decisions are counted in `concord_warmup_decisions_total{pool,verdict}` (dedicated pools are labelled `dedicated`, never with an organization).

**Enforcement in the core.** The warmup gate (policy gate 16, after every quota) counts each accepted recipient against `warmup:<pool>:<family>:<UTC day>` in the shared rate limiter. A pool with at least one `active` IP is not capped by the core (warm capacity; KumoMTA's per-source shaping holds the warming IPs' share). A pool whose IPs are all warming may carry the sum of their caps per family and day. A pool with no IP that may send (all paused, draining, quarantined or retired) has a cap of 0. Beyond the cap the message is refused with `RATE_LIMITED` and `retry_after` set to the time until the next UTC midnight (an hour when the cap is 0): the sender retries and mail waits instead of reaching a cold IP. A pool without any inventory is not capped.

**KumoMTA.** `concord-core egress render -file egress` prints the KumoMTA sources (one per sendable IP, with `source_address` and `ehlo_domain`) and pools, with weights that follow each IP's stage (a warm IP 100, a warming IP proportionally to its cap, at least 1). `concord-core egress render -file shaping` prints a per-source `max_message_rate = "<cap>/d"` for each warming IP at `gmail.com`, `outlook.com`, `yahoo.com`, `icloud.com` and `default`, to be merged with `deploy/kumomta/shaping.toml`. The `default` entry applies per destination site, so the `other` family is a per-site limit in KumoMTA and a per-pool limit in the core; the core's count is the binding one. Re-render after each daily decision (the operator job that ships the files to KumoMTA does this). `concord-core egress list` shows the inventory with each IP's stage and cap, `egress sync` syncs the file at once.

### 4.3 Per-ISP traffic shaping

KumoMTA `shaping.toml` sets connection, message-rate, and concurrency limits per destination (Gmail, Microsoft, Yahoo, iCloud, GMX/Web.de, and others), with automatic suspension on `421 4.7.0` throttling responses and exponential retry.

### 4.4 Feedback loops & signals ingested automatically

- **Bounces:** VERP return-path → RFC 3463 classification → hard bounces suppressed instantly (globally for invalid mailboxes). See §4.5.
- **Complaints:** Yahoo CFL, Microsoft JMRP, and ARF reports → suppression for the tenant plus a breaker counter. Gmail Postmaster Tools API supplies spam-rate signals.
- **DMARC `rua` / TLS-RPT** reports → per-domain daily summaries, shadow-sender detection, and a warning on the domain's breakers when Concord's own IPs fail DMARC (§4.8).
- **DNSBL watchdog** (Spamhaus ZEN via DQS, Barracuda, SpamCop by default) every 15 min in the Mail Core, plus every 30 min from CI (§7). Whole-network listings such as UCEPROTECT Level 3 are not queried ([ADR-029](./adr/ADR-029-hetzner-cloud-hosting.md)). A listed sending IP is quarantined out of its pool automatically, an alert pages, and the delisting runbook is linked (§4.9).

### 4.5 Delivery through KumoMTA and asynchronous results

With `CONCORD_TRANSPORT_DRIVER=kumomta` the core injects every recipient separately through KumoMTA's HTTP API (`POST /api/inject/v1`, bearer or basic auth over TLS). The message is the core's DKIM-signed MIME, sent verbatim (`template_dialect: Static`); KumoMTA never signs.

**VERP return path.** Each recipient's envelope sender is `<token>@bounce.<verified domain>`, the aligned return path that customers CNAME to the platform bounce host ([DNS.md](./DNS.md)). It is built from the verified sending domain, not from the From address, which the alignment gate also allows on a subdomain that has no return-path record. The token (`internal/core/verp`) is `b` + 63 lower-case base32 characters, exactly the 64-character local-part limit: organization ID, message ID and the recipient's position in the message, with a 48-bit truncated HMAC-SHA256 under `CONCORD_VERP_SECRETS`. A result is attributed from the token alone; the reported recipient must match the one the token names, and nothing else in a report can select a tenant. The keyring rotates: the first secret signs, all verify.

**Shaping metadata.** The core prepends `X-Concord-Tenant`, `X-Concord-Pool` and `X-Concord-Stream`. `deploy/kumomta/init.lua` turns them into the queue's tenant and campaign (so queues are per tenant and pool, `campaign:tenant@domain`) and removes them before delivery. Pools: `dedicated` (→ `ded_<org>`) for enterprise-dedicated tenants, `mkt` for marketing and `tx` for transactional mail of verified organizations, and `probation` for every other tier (probation, suspended, unknown). An unknown pool falls back to `probation` in KumoMTA too, never to a better reputation. Per-ISP limits are in `deploy/kumomta/shaping.toml`.

**Injection outcomes.** KumoMTA's acceptance is the `sent` event. A refused connection, 429 or 503 is retried (KumoMTA did not take the message); a timeout, other 5xx, failed authentication or a route error (404, 405 and other 4xx: a wrong `CONCORD_KUMOMTA_URL` or KumoMTA version) defers the recipient and the outbox retries later. Only a refusal of the message itself (400, 413, 422) bounces the recipient (`554 5.3.0`).

**Results.** KumoMTA's log hook posts `Delivery`, `TransientFailure`, `Bounce`, `Expiration` and `Feedback` records to concord-worker (`POST /kumomta/events`, bearer secret; 400, 413 and 415 replies drop a record, every other failure is retried for 3 days), which relays them to `DeliveryEventService.RecordDeliveryResults`. The core records, in one transaction per organization:

| Record | Event | Suppression |
| :--- | :--- | :--- |
| `Delivery` | `delivered` | — |
| `TransientFailure` | `deferred` (class in the detail); the recipient stays `sent`, since KumoMTA owns the retry | never |
| `Bounce`, class **hard** | `bounced` | tenant, every stream; platform-wide too when the status is X.1.x (bad mailbox, bad domain, null MX) |
| `Bounce`, class **soft**, **block** or **policy** | `bounced` | never (block and policy feed reputation monitoring, they are not the recipient's fault) |
| `Expiration` | `bounced` (`expired …`) | never |
| `Feedback` (`abuse`, `fraud`, `virus`, `other`) | `complained` | tenant, the message's stream |
| `Feedback` (`not-spam`, `auth-failure`, …) | — (ignored) | — |

Bounce classes (`internal/core/bounce`), from the enhanced status code first and the reply text when the code is missing or ambiguous: **hard** — 5.1.x except 5.1.7/5.1.8 (sender-side), 5.2.1, 5.4.4, and 5.0.0/5.2.0/5.7.1 or a bare 5xx whose text says the user is unknown; **soft** — every 4xx, 5.2.2 mailbox full, 5.3.x, 5.4.x, 5.5.x; **block** — 5.7.1/5.7.0 mentioning a blocklist, reputation, spam or rate limit, 4.7.28/5.7.28; **policy** — 5.1.7, 5.1.8, 5.2.3, 5.3.4, 5.6.x and the rest of 5.7.x (SPF, DMARC, PTR, relay denied). A 4xx is never hard.

Recording is idempotent by KumoMTA's record (spool ID, type, attempt, time): event and suppression IDs derive from it, and events already in the timeline are skipped, so KumoMTA may redeliver. A redelivered hard bounce writes its platform-wide suppression again, because that write happens after the tenant transaction and may have failed. A recipient's status never moves back to an earlier stage (queued or deferred, sent, settled), so a result recorded before the dispatcher's own `sent` event is kept. Every recorded event enqueues customer webhooks in the same transaction (`email.delivered`, `email.bounced`, `email.complained`, …).

Every recorded result also feeds the reputation counters (§4.7): per organization stream, per sending-domain stream and per pool, counted once per KumoMTA record. A failure to count is logged and counted (`concord_reputation_errors_total{operation="observe"}`) and never fails the recording.

Not yet covered: out-of-band DSNs and ARF reports arriving by SMTP at the bounce host (a `Feedback` record is attributed by its `Original-Mail-From`; its recipient comes only from `Original-Rcpt-To`, and the VERP token decides when an FBL redacts it).

### 4.6 One-click unsubscribe (RFC 8058)

With `CONCORD_UNSUBSCRIBE_SECRETS` and `CONCORD_UNSUBSCRIBE_BASE_URL` set, the core gives every marketing recipient its own unsubscribe link (`internal/core/unsubscribe`):

- **Headers.** At delivery, before DKIM signing, the core prepends `List-Unsubscribe: <https://unsub.…/u/{token}>` and `List-Unsubscribe-Post: List-Unsubscribe=One-Click` to a marketing message that has no `List-Unsubscribe` of its own. Both names are in the signed header list (`h=`), so a header changed in transit breaks DKIM. Because the token differs per recipient, such a message is signed and handed over once per recipient; a transport failure after some copies went out records those and defers the rest. Only an `https` URI is offered: Concord has no inbound path for a `mailto:` unsubscribe. Messages that carry their own `List-Unsubscribe` are sent unchanged, and transactional mail never gets the platform header.
- **Policy.** Gate 10 still refuses a marketing message whose `List-Unsubscribe` or `List-Unsubscribe-Post` is half set or wrong. When the platform headers are configured, a marketing message with neither header passes, because the core adds them; without the variables, gate 10 behaves as before and requires the caller's own headers. A marketing message that reaches delivery with no header configuration is bounced (`no unsubscribe header configured`) instead of being sent non-compliant.
- **Token.** 84 base64url characters: version, a 12-byte synthetic IV and the AES-256-GCM sealed organization ID, message ID, recipient position and stream. It contains no address and no readable ID; any change fails authentication. The keyring rotates like `CONCORD_VERP_SECRETS`: the first secret seals, every secret opens, and every key is tried on each token so the time taken does not reveal which one matched ([OPERATIONS.md](./OPERATIONS.md)).
- **Processing.** The edge role of concord-api answers `POST /u/{token}` with body `List-Unsubscribe=One-Click` by calling `EdgeService.Unsubscribe`. The core opens the token, finds the recipient in the message and, in one tenant transaction, adds a suppression with reason `unsubscribed` for the token's stream, records an `unsubscribed` event (which enqueues the `email.unsubscribed` webhook) and an audit entry (`suppression.unsubscribe`, actor `concord-edge`). A repeat finds the suppression and changes nothing. `GET /u/{token}` only shows a confirmation page with a button that posts the same form: link scanners and previews that follow the URL never unsubscribe anyone.
- **Campaigns.** A campaign (`/v1/campaigns`, [API.md §6e](./API.md#6e-campaigns)) is a marketing send to an audience, one message per contact, and each goes through gate 10 and the delivery path above, so each copy carries its own token. `TestCampaignOneClickUnsubscribeEndToEnd` (`internal/core/app`) runs the Gmail one-click path: it fans a campaign out, reads the `List-Unsubscribe` and `List-Unsubscribe-Post` headers of the bytes KumoMTA received, POSTs to the URL in them through the edge role, and checks that the contact is `unsubscribed`, the address suppressed on the marketing stream, and that the next campaign to the audience skips the person. Campaign mail is not a separate queue subject yet: the marketing lane is fair-share per organization (`mkt.batch.<org>`), not per campaign, so a customer's two campaigns share their organization's turn.
- **Scope.** The suppression covers the token's stream for the whole organization, so later marketing sends to the address are refused by gate 5 (`SUPPRESSED`) within the same second. Transactional mail is not affected.

### 4.7 Circuit breakers and the volume anomaly detector

**Subjects.** A breaker covers an organization's stream (`organization` scope, `transactional` or `marketing`) or one sending domain's stream (`domain` scope). The anomaly detector has one `volume` breaker per organization. State is shared across replicas in Valkey (`CONCORD_RATELIMIT_DRIVER=valkey`, keys under `rep:`); transitions are compare-and-swap, so concurrent replicas never double-trip. Each replica caches a breaker it read for 5 s.

**Signals.** Delivery results are counted in two windows: the last 5 minutes (a sudden burst) and the last 24 hours. A rate is judged only on a large enough sample, so a tiny sender never trips on one bad address:

| Signal | Warn | Trip | Minimum sample |
| :--- | :--- | :--- | :--- |
| Hard-bounce rate (hard bounces ÷ final outcomes) | ≥ 2% | > 4% | 100 final outcomes and 3 hard bounces in the window |
| Complaint rate (complaints ÷ deliveries) | ≥ 0.05% | > 0.08% | 1,000 deliveries and 3 complaints in the window |

The trip thresholds are ADR-008's; the warn thresholds are the warmup's clean-day limits. They can be tightened with `CONCORD_REPUTATION_*` ([DEVELOPMENT.md](./DEVELOPMENT.md)); relaxing them needs an ADR.

**States.**

| State | Sending | Leaves when |
| :--- | :--- | :--- |
| `closed` | normal | a rate reaches warn (→ `warning`) or trip (→ `open`) |
| `warning` | normal; audited so admins can act early | rates fall back (→ `closed`) or trip (→ `open`) |
| `open` | refused with `SENDING_PAUSED`, `retry_after` = the cool-down left | the cool-down ends (→ `half_open`, automatically) |
| `half_open` | at most 100 recipients an hour per subject (`CONCORD_REPUTATION_HALF_OPEN_HOURLY_LIMIT`), beyond it `SENDING_PAUSED` | 200 clean final outcomes, or 24 h without a new trip (→ `closed`); a rate past the trip threshold on at least 20 outcomes (→ `open`, next cool-down) |

The cool-down is 1 h after the first trip and doubles with each trip within 7 days, up to 24 h. The **third trip within 7 days requires review**: the breaker stays open with `review_required` until an operator resets it ([runbook](./runbooks/breaker-tripped.md)). The sweep that moves due breakers to half-open runs every 30 s in every replica.

**Volume anomaly.** Every message's recipients are counted into the organization's current hour (policy gate 15). If the hour would pass `max(1,000, 5 × the 95th percentile of the organization's hourly volume over the last 7 days)` (hours without traffic count as zero, so a new organization starts at the floor), the message is refused and the organization is **held for review**: the `volume` breaker opens with cause `volume_spike` and `review_required`, and every later message is refused with `SENDING_PAUSED` (`retry_after` 1 h) until an operator releases it. A release suspends the detector for 24 h (`-exempt`), so the baseline can catch up with a legitimate new volume.

**Every transition** is audited in the organization's audit log as a system action (`circuit_breaker.<scope>.<tripped|half_open|closed|warning|reset>`, result `SENDING_PAUSED` while open), logged with organization, scope, stream, cause and states (never addresses), counted in `concord_reputation_breaker_transitions_total{scope,stream,from,to,cause}` (no organization or domain label), and, when the breaker opens or leaves `open`, delivered as the `sending.paused` or `sending.resumed` webhook ([API.md §5](./API.md#5-webhooks)). The send path fails closed: when the breaker store cannot be read, messages are refused with `UNAVAILABLE` (retryable).

**Visibility.** Tenants see their breakers, the windows' counts, this hour's volume against the anomaly limit and the thresholds through `GET /v1/reputation` ([API.md §6a](./API.md#6a-sending-reputation)), `ReputationService.GetReputation` and the MCP tool `deliverability.health`.

**External warning: DMARC failures.** A DMARC aggregate report showing Concord's own egress IPs failing DMARC for a domain (§4.8) moves both of the domain's stream breakers from `closed` to `warning` with cause `dmarc_failures` for 72 h. It never pauses sending and never changes a breaker that is already warning for another cause, open or half-open; a later report extends it. Clean delivery results do not clear it before it expires. Like every transition it is audited and counted.

**Operator reset.** `concord-core reputation reset -org <id> -scope organization|domain|volume [-stream …] [-domain <id>] [-exempt 24h]` closes a breaker (cause `operator`, audited, `sending.resumed`). It runs with the core's environment, as a platform operator, never from a tenant credential.

### 4.8 DMARC and TLS-RPT reports

Mailbox providers send DMARC aggregate reports (RFC 7489, XML) to the `rua` of each customer domain's DMARC record and SMTP TLS reports (RFC 8460, JSON) to the `rua` of its TLS-RPT record. Both addresses are the domain's own: `dmarc+<token>@<report host>` and `tlsrpt+<token>@<report host>` ([DNS.md, Report addresses](./DNS.md#report-addresses)).

**Ingestion.** `FeedbackIngestService.IngestReport(recipient, data)` takes one report as it arrived (plain, gzip or zip with one file) with the address it was sent to. It is a platform service RPC: only the reports service token (`CONCORD_REPORTS_TOKEN`) opens it; tenant keys and every other service token are refused. The Stalwart inbound path will call it for every message to the report mailbox (not built yet); until then `concordctl deliverability import-report --recipient <address> <file>` sends a saved report (environment `CONCORD_CORE_URL`, `CONCORD_REPORTS_TOKEN`; exit 0 stored or duplicate, 1 dropped or failed, 2 usage). Ingestion is never on the send path: when it is down, reports wait in the mailbox and sending is unaffected.

**Tenant mapping.** The recipient token decides the tenant, never the report alone. The core looks up the domains the report names (`policy_published/domain` for DMARC, every `policy-domain` for TLS-RPT, at most 8), recomputes each one's token and keeps the report under the first whose token is the one in the address. A report naming a domain the address does not belong to, an unknown domain or a forged token is **dropped** (counted, not an error), so a tenant cannot write into another tenant's reports by naming its domain.

**Parsing** (`internal/core/feedback/report`, fuzzed) is strict and bounded: at most 10 MiB received and 32 MiB decoded (no nested archives, no trailing data after the gzip stream), no DTD or entities, element depth 16, 50,000 records, a report period of at most 31 days that does not end in the future, counts that cannot overflow when summed. Anything else is rejected as `INVALID_ARGUMENT` and is not retried.

**What is stored** (`feedback_reports`, `dmarc_report_rows`, `tls_report_rows`, all under RLS): the reporter's organization name, its report ID, the period and, summed per UTC day of the period's start, per DMARC source IP the message counts with aligned DKIM and SPF passes, DMARC passes and dispositions, or per TLS policy type and result type the session counts. Message content, recipient addresses and the TLS failure details' IPs and MX names are never stored. A report is stored once per domain, reporter and report ID (a duplicate is acknowledged and changes nothing), and at most 200 reports per domain in 24 hours (`CONCORD_FEEDBACK_DAILY_QUOTA`); the rest are dropped. Reports are kept 13 months (395 days) and purged hourly by every replica (`CONCORD_FEEDBACK_PURGE`), oldest first.

**Signal.** For a stored DMARC report, the messages from the platform's egress IPs (the egress inventory) are summed: when at least 50 of them were reported and 5% or more failed DMARC, the domain's breakers warn (§4.7) and `concord_feedback_dmarc_platform_failures_total` grows. Failures from other IPs are the customer's other senders or spoofers; they show in the summary and never warn. A failed warning is logged; the report is stored either way. Runbook: [dmarc-failure-spike.md](./runbooks/dmarc-failure-spike.md).

**Reading.** `GET /v1/domains/{id}/dmarc` and `GET /v1/domains/{id}/tls-reports` (`analytics:read`, `?days=1..400`, default 30; [API.md](./API.md#6b-dmarc-and-tls-reports)), `FeedbackService` over ConnectRPC, and the MCP tools `deliverability.dmarc_summary` and `deliverability.tls_summary`, which return reporter names as untrusted content.

**Metrics** (no organization or domain label): `concord_feedback_reports_total{kind,outcome}` (`stored`, `duplicate`, `dropped`, `invalid`) and `concord_feedback_dmarc_platform_failures_total`.

### 4.9 DNS blocklist watchdog

With `CONCORD_DNSBL_ZONES` set (for example `spamhaus,barracuda,spamcop`; Spamhaus needs `CONCORD_SPAMHAUS_DQS_KEY`, because its public mirror refuses queries from cloud resolvers), every Mail Core replica checks every egress IP of the inventory that is not retired against each list every 15 minutes (`CONCORD_DNSBL_INTERVAL`). Answers are classified per list: an `127.0.0.x` answer is a listing, no answer is clean, and a lookup error or a Spamhaus error code (`127.255.255.x`: refused, rate-limited, bad key) is a **failed lookup**, never a listing and never a clean result.

- A **listed** IP that can send (`warming` or `active`) is set to `quarantined`: it leaves its pool's warmup capacity at once and KumoMTA stops using it with the next rendered inventory. Restarts do not undo it: a declared `warming` or `active` status does not lift a quarantine; only `concord-core egress release -ip <ip>` does (after a fresh check finds it on no list, back to `warming` from the stage it had reached, judged from today), or declaring it `paused`, `draining` or `retired`.
- A **failed lookup** changes nothing; it is counted and retried on the next pass.
- `concord-core egress blocklist` runs one pass now and exits 1 when anything is listed or a lookup failed.

Metrics (no organization label): `concord_ip_dnsbl_listed{ip,rbl}` (1 listed, 0 clean), `concord_dnsbl_checks_total{rbl,status}` and `concord_dnsbl_quarantines_total{pool}`. Runbook: [ip-blocklisted.md](./runbooks/ip-blocklisted.md).

### 4.10 Click and open tracking (opt-in)

Tracking is off for every domain and every message until a customer turns it on. It exists to give senders click and open signals without a shared tracking domain, which mailbox providers and spam filters treat as a reputation risk (§3 `URL_SHORTENER`), so the links always point at the customer's own `links.<domain>`.

- **Opt-in, in three steps.** A domain can turn tracking on (`PATCH /v1/domains/{id}` with `tracking_enabled: true`) only when `links.<domain>` (a CNAME to the platform's tracking host, `CONCORD_DNS_TRACKING_HOST`) has verified in the DNS plan and the certificate for that host is installed (`tracking_certificate_ready`); otherwise the call fails with `422 TRACKING_NOT_READY` naming the missing step. The certificate is automatic: when the `links.<domain>` CNAME verifies, the edge obtains the certificate for exactly that host (ACME HTTP-01, after the core confirms the host) and the core sets `tracking_certificate_ready`; it is cleared when the certificate is removed or lapses ([OPERATIONS.md](./OPERATIONS.md#edge-certificates)). On a platform without `CONCORD_EDGE_CERTIFICATES` staff still set the flag by hand (`concordctl admin domain tracking-certificate --ready <domain>`, audited as `domain.tracking_certificate`); with automation on that command is refused. Just after the CNAME verifies, `422 TRACKING_NOT_READY` says the certificate is being issued; try again in a few minutes. A message can still opt out (`tracking: false`), and a transactional message is tracked only when it asks for it (`tracking: true`). Platforms without `CONCORD_TRACKING_SECRETS` and `CONCORD_DNS_TRACKING_HOST` offer none of this.
- **Rewrite at delivery.** After the policy decision and before DKIM signing, the core rewrites the `http` and `https` links of the HTML part to `https://links.<domain>/c/{token}` and adds a 1x1 pixel `https://links.<domain>/o/{token}` before `</body>` (`internal/core/tracking`). Content lint and policy see the original message, so rewriting can never move a verdict. Because the tokens differ per recipient, a tracked message is signed and handed over once per recipient, like one with the platform's unsubscribe headers (the two combine: the unsubscribe headers are prepended first, then the rewrite, then the signature, so a changed link breaks DKIM).
- **Never rewritten.** `mailto:` and `tel:` links, other schemes, fragments, the platform's own unsubscribe URLs and the URLs of the message's `List-Unsubscribe`, links whose URL contains `unsubscribe`, `opt-out`, `optout` or `opt_out`, links marked `data-concord-no-track`, links over 512 bytes or not printable ASCII, and the plain-text part. A message beyond 512 KiB of HTML, more than 1024 links, malformed MIME, an unknown charset or a nesting deeper than 8 is sent as it is: tracking degrades, delivery does not. Multipart structure, preambles, epilogues and transfer encodings are preserved; a part whose lines grow beyond 990 bytes is re-encoded as quoted-printable.
- **Token.** AES-256-GCM with a synthetic IV, base64url, at most 1024 bytes, under the keyring `CONCORD_TRACKING_SECRETS` (the first secret seals, every secret opens). It holds the kind (click or open), the organization and message IDs, the recipient position, the link position, an expiry (`CONCORD_TRACKING_TOKEN_TTL`, default 365 days) and, for a click, the destination URL itself. The destination is inside the authenticated token, so nothing a request can change selects it: there is no redirect parameter and no stored URL to tamper with. The core reads no address from it, and recipients are found by position, like unsubscribe tokens.
- **Edge.** The edge role serves `GET /c/{token}` (a `302` to the sealed destination) and `GET /o/{token}` (a 43-byte GIF, always, so an invalid token reveals nothing) on `links.<domain>` hosts and asks the core (`EdgeService.RecordClick` and `RecordOpen`) to open the token. An invalid, expired or forged token, or one used on another host, is the uniform `404`; the edge also refuses to redirect to anything but an absolute `http` or `https` URL. The edge holds no tenant state.
- **Events.** In one tenant transaction the core records `opened` or `clicked` (which enqueues `email.opened` or `email.clicked`) with the detail `class=<human|likely_bot|prefetch>` (and, for a click, `link=<n>`); it stores no IP address, no User-Agent and no URL. A scanner that follows links or an Apple Mail Privacy Protection fetch is classed `likely_bot` or `prefetch` and recorded as a machine open, not dropped, so senders can filter them. A domain that turned tracking off, a recipient who is suppressed (including by unsubscribing), a deleted message or a suspended domain records nothing; the click still redirects (the link was authentic), but a suspended domain's links are `404`.
- **Retention.** Events are rows of `email_events` and follow its 13 months ([COMPLIANCE.md §3](./COMPLIANCE.md#3-data-retention-schedule)). Nothing else is stored.
- **Metrics** (no domain, organization or recipient labels): `concord_tracking_rewrites_total{outcome}` (`rewritten`, `no_html`, `skipped`, `malformed`), `concord_tracking_links_rewritten_total`, `concord_tracking_token_failures_total{reason}` (`invalid`, `expired`, `wrong_kind`, `host_mismatch`, `domain_suspended`) and `concord_tracking_events_total{kind,class,outcome}`; the machine share of opens is the non-`human` classes. No alert is defined: a rise in token failures is a scanner or an attacker guessing, which the edge rate limit absorbs, and nothing an operator can fix.
- **Known limits.** Apple Mail opens are always classed `prefetch`, so open counts understate human opens. Removing the `links.<domain>` CNAME after turning tracking on breaks the links of mail already sent (the domain should turn tracking off first; automation removes the certificate when the CNAME stops verifying, so old links then fail TLS until the record returns). A click token cannot be revoked before it expires except by removing its secret from the keyring. There is no per-event de-duplication beyond the edge's rate limit.

Gate 10 and the other policy gates are unaffected, and tracking never changes a verdict. Consent for tracking is the sender's duty ([COMPLIANCE.md §4](./COMPLIANCE.md#4-anti-spam-law-and-acceptable-use)).

### 4.11 BIMI (opt-in, behind DMARC enforcement)

BIMI puts the brand logo next to a domain's mail in the inboxes that support it, and those inboxes show it only for mail whose DMARC policy is enforced. A customer sets a logo URL and optionally a VMC or CMC certificate URL per domain (`PATCH /v1/domains/{id}`, `bimi_logo_url` and `bimi_certificate_url`); the DNS plan then offers `default._bimi.<domain>` only while the domain's observed DMARC record is `p=quarantine` or `p=reject` with no `pct` below 100, and `bimi_notice` of the plan says why it is withheld otherwise. That keeps the plan from suggesting a record the mailbox providers would ignore, and ties the logo to the work that matters first: moving DMARC off `p=none` once the reports show only legitimate sources ([§4.8](#48-dmarc-and-tls-rpt-reports)). The core validates the URLs (https, bounded, no quotes or semicolons, a public host name) and never fetches them; the record is checked for drift like the other optional records and never degrades a domain. Details in [DNS.md](./DNS.md#bimi-as-built).

---

## 5. Abuse prevention (platform never sends spam)

| Control | Detail |
| :--- | :--- |
| Probation trust tier | Low quota, probation pool, Rspamd blocking, no marketing stream until verification |
| Signup verification | Business-domain email, domain age via RDAP (> 30 days preferred), payment method, disposable-domain blocklist |
| List import hygiene | Consent source and timestamp required; syntax, MX, role-account, and known-trap checks; mandatory double opt-in for imported lists with unknown provenance |
| Anomaly detector | Hourly volume > 5× the 7-day hourly p95 (and above 1,000) → the organization is held for review and notified (`sending.paused`, §4.7). Sudden new recipient domains and content-hash bursts across tenants are not implemented yet |
| Agent safeguards | MCP/tool sends capped per token and hour; no bulk-send tool; recipients must be explicit tool arguments ([ADR-014](./adr/ADR-014-mcp-and-llm-tool-calling-gateway.md)) |
| Credential compromise | AUTH lockouts, credential anomaly (new ASN or geo), instant revocation via NATS cache invalidation (< 2 ms cluster-wide) |
| Circuit breakers | Bounce > 4% or complaints > 0.08% → the organization's or domain's stream pauses automatically, the transition is audited and sent as a webhook, and sending resumes at a reduced rate after a cool-down; the third trip in 7 days needs review (§4.7) |

---

## 6. Inbound: keeping inboxes clean

- **Stalwart spam filter:** SPF/DKIM/DMARC/ARC verdicts, DNSBL/URIBL, Bayes, header heuristics, greylisting for unknown senders (optional), reputation, and per-tenant thresholds.
- **ClamAV** on every attachment (fail closed: `451 4.3.0` temporary deferral when the scanner is unavailable).
- **DMARC enforcement** on receive: honor `p=reject`, quarantine `p=quarantine`.
- **Lookalike and display-name spoof** warnings in webmail (Punycode homographs, executive display-name impersonation).
- **User feedback:** "Report spam" and "Not spam" train per-mailbox Bayes and feed the tenant's quarantine policy.
- **Backscatter prevention:** reject at SMTP time (never accept-then-bounce) for unknown recipients and policy failures.

---

## 7. Continuous verification (`deliverability.yml` + runtime)

| Check | Frequency | Failure action |
| :--- | :--- | :--- |
| DNSBL status of every egress IP (`concordctl deliverability dnsbl`; in the core, §4.9) | 15 min (runtime) / 30 min (CI) | Quarantine the IP (runtime), page |
| Platform SPF, DMARC, DKIM, DMARC report authorization and mailbox, MTA-STS, TLS-RPT (`audit-dns`) | 30 min | Page |
| FCrDNS PTR ↔ A/AAAA of every egress IP; the PTR name is the EHLO name (`fcrdns`) | 30 min | Page |
| MTA-STS certificate valid for ≥ 14 days (`tls-expiry`) | 30 min | Page |
| **Seed-inbox placement test** (`seed-test`): send through each pool to seed mailboxes, read via IMAP, assert folder = Inbox and `Authentication-Results` shows spf/dkim/dmarc=pass | 30 min, once enabled | Page; will block production promotion |
| Incoming DMARC and TLS-RPT reports (§4.8) | as they arrive | Breaker warning; [runbook](./runbooks/dmarc-failure-spike.md) |
| Template lint + Rspamd score for all active templates | Nightly | Notify tenant |
| Google Postmaster spam rate / domain reputation | Daily | Breaker + alert if spam rate > 0.1% |

The CI checks run from `.github/workflows/deliverability.yml` only while the repository variable `DELIVERABILITY_ENABLED` is `true` (they need the live platform zone and the `SPAMHAUS_DQS_KEY` secret); a failure on the schedule pages on-call. Each `concordctl deliverability` check exits 0 when everything passed, 1 when it found a problem or could not check (checks fail closed) and 2 on a usage error. Pull requests that change the workflow or the commands run their tests instead.

**The seed-inbox test** (`concordctl deliverability seed-test`, [`internal/seedtest`](../internal/seedtest)) needs the provisioned seed mailboxes ([bootstrap runbook](./runbooks/bootstrap.md)) and one sender credential per pool. Its job has its own switch, `vars.SEED_INBOX_ENABLED`, so enabling the other checks does not page every 30 minutes before the seed mailboxes exist. TLSA and BIMI are not audited yet.

**Running the seed-inbox test.**

- **Sending.** One message per pool, submitted over SMTP (port 465 implicit TLS, or 587 with STARTTLS; [SMTP.md](./SMTP.md)) from `seed-<pool>@<seed domain>`, a platform-owned domain that is verified in each sending organization, to every seed address at once. The subject carries a unique tag (`seed-<pool>-<16 hex>`). **The credential decides the pool** (§4.1: tier and stream), so each pool is sent with its own key from an organization in the right tier: `tx` and `probation` use the transactional stream, `mkt` adds `X-Concord-Stream: marketing`. Marketing mail has no REST send endpoint, which is why the test uses SMTP.
- **Reading.** Each seed is polled over IMAP with implicit TLS (there is no plaintext mode) every `--poll-interval` until `--timeout`. The tag is searched in INBOX first, then the junk folders, then every other folder except Sent, Drafts, Trash, All Mail and Flagged. A junk folder is one with the `\Junk` attribute or a name containing `spam`, `junk` or `bulk` (Gmail `[Gmail]/Spam`, Outlook `Junk Email`, Yahoo `Bulk`). IMAP does not expose Gmail's category tabs: a Promotions message reads as `inbox`.
- **Authentication.** The topmost `Authentication-Results` header with a DMARC result is read (with `authserv_id` set for a seed, only headers of that server count). The report holds `spf`, `dkim`, `dmarc` and `arc` as result words (`missing` when absent), `dkim_domain` (the `d=` of the aligned passing signature) and `dkim_aligned` (relaxed: same organizational domain as the From domain). Authentication **passes** when SPF, DKIM and DMARC are `pass` and `dkim_aligned` is true.
- **Cleanup.** Found test messages are deleted from the seed mailboxes (`--delete`, on by default; `--delete=false` keeps them for debugging).

Configuration (secrets from repository secrets, never printed; the report names seeds by their `name`, not their address):

| Setting | Where | Meaning |
| :--- | :--- | :--- |
| `SEED_IMAP_CREDENTIALS` | secret | JSON array `[{"name","host","port","user","password","address","authserv_id"}]`; `port` defaults to 993, `address` (the recipient) to `user` |
| `SEED_SMTP_CREDENTIALS` | secret | JSON object `{"tx":{"username","password"},"mkt":{...},"probation":{...}}`, the submission login of each pool |
| `SEED_SMTP_ADDRESS`, `--smtp-address` | variable | `host:port` of SMTP submission |
| `SEED_FROM_DOMAIN`, `--from-domain` | variable | the seed sending domain |
| `--pools` | flag | default `tx,mkt,probation` |
| `--timeout`, `--poll-interval` | flags | default 5 m and 10 s |
| `--max-bad-fraction` | flag | default 0.25 |
| `--delete` | flag | default true |

**Report and exit code.** The JSON report goes to stdout: per pool the `tag`, `stream`, `send_error` and `bad_fraction`, and per seed `folder` (`inbox`, `spam`, `missing`, `other:<name>`), `latency_ms` (from the end of submission to the poll that found it, so up to one poll interval too long), `auth`, `auth_passed`, `deleted` and `error`; plus `passed` and `failures`. Failures are also printed to stderr as `FAIL` lines. The exit code is 0 when every pool passed, 1 when a pool failed, and 2 for a usage or configuration error. A pool fails when

1. its message could not be sent;
2. a message that arrived is not authentication-pass and aligned, **whatever the threshold**; or
3. the share of its seeds with the message in `spam` or `missing` is **above** `--max-bad-fraction`. The default 0.25 means one bad seed of three fails a pool, one of five does not. A message in `other:<name>` is reported but is not counted.

**When it fails.** `send_error`: the sender credential or the seed domain is wrong, or policy refused the message (see the reason in the error; [API.md](./API.md) lists them). Authentication not pass: the DNS records or the DKIM key drifted ([dns-drift.md](./runbooks/dns-drift.md), [dkim-rotation.md](./runbooks/dkim-rotation.md)). `spam` at one provider: check that provider's postmaster programme and the pool's IPs ([ip-blocklisted.md](./runbooks/ip-blocklisted.md)); `spam` everywhere: the content or domain reputation, or a blocklisting. `missing` with an `error`: the seed is unreachable or its app password expired, which is a seed problem and not a placement problem; renew it ([bootstrap.md](./runbooks/bootstrap.md)). `missing` without an error: the message was delayed beyond the deadline or silently dropped; check the message's events and the queue ([delivery-queue.md](./runbooks/delivery-queue.md)).

TLSA and BIMI are not audited yet.

---

## 8. Operator checklist before opening signups

- [ ] Egress IPs are clean (not on any DNSBL) and PTRs are set; the warmup plan is running.
- [ ] Platform domain DMARC is at `p=reject`; MTA-STS is `enforce`; TLS-RPT reports are received.
- [ ] Postmaster Tools, SNDS/JMRP, and Yahoo CFL are registered and ingesting.
- [ ] `abuse@` and `postmaster@` are routed to a monitored queue (RFC 2142).
- [ ] The seed-inbox test has been green for 7 days.
