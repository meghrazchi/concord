# Changelog

All notable changes to Concord are recorded here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/spec/v2.0.0.html). The release process is described in [docs/GIT_FLOW.md](./docs/GIT_FLOW.md).

## [Unreleased]

### Added

- Console identity in the Mail Core (`internal/core/identity`): sign-up with e-mail verification, password login (Argon2id) with an optional TOTP second step and hashed recovery codes, opaque server-side sessions with idle and absolute expiry and rotation on login and privilege changes, password change and reset (ending every session), organizations created from the console, memberships with the roles owner, admin, developer, marketer and mailbox_user mapped onto API-key scopes (new `member:read` and `member:write`), and single-use invitations. Every token is stored as its SHA-256 only, answers never reveal whether an address has an account, attempts are limited per account and per client address, and every identity event is audited (membership changes also in the organization's audit log).
- `IdentityService` (additive proto), served only to the console's service token `CONCORD_CONSOLE_TOKEN`.
- Migrations `00005_console_identity` (users, recovery codes, sessions, tokens and identity events, reachable only by the new `concord_identity` role) and `00006_org_members` (memberships and invitations under tenant row-level security). The postgres identity store uses its own pool (`CONCORD_IDENTITY_DATABASE_URL`).
- Identity e-mail is sent as a platform organization through the normal send path (`CONCORD_IDENTITY_MAIL_ORG_ID`, `CONCORD_IDENTITY_MAIL_FROM`, `CONCORD_CONSOLE_URL`); production refuses to start without them.
- Console endpoints in `concord-api` under `/console/v1` (`CONCORD_CONSOLE_TOKEN`, `CONCORD_CONSOLE_ORIGIN`): `__Host-` session cookie (HttpOnly, Secure, SameSite=Lax), Origin and CSRF-token checks on unsafe requests, no CORS (docs/API.md §9, THREAT_MODEL T27).
- `CONCORD_TRUSTED_PROXIES` in `concord-api`: behind the listed proxies the client address is the right-most untrusted `X-Forwarded-For` entry, so per-address limits apply per client rather than to the ingress as a whole. Required when `CONCORD_ENV=prod`.
- Usage metering (ADR-027 addendum). Migration `00007_usage_daily` adds `usage_daily`: per organization, UTC day and stream, the counts of messages, accepted, rejected and suppressed recipients, bytes, and sent, delivered, deferred, bounced and complained events. Tenants can read it under row-level security; only the metering function writes it. `00008` adds the concurrent partial indexes the aggregator scans.
- Usage aggregator in the Mail Core (`CONCORD_USAGE_AGGREGATOR`, `_INTERVAL`, `_BATCH`). Every replica may run it. Each pass claims unmetered `messages` and `message_events` rows (`SKIP LOCKED`), stamps `metered_at` and adds them to `usage_daily` in one statement, so each row is counted exactly once. Rows written before the migration are metered on the first passes. Sandbox messages (`concord_test_` keys) and their events are not counted. Metrics: `concord_usage_metered_total{kind}`, `concord_usage_meter_failures_total` and `concord_usage_meter_duration_seconds` (no organization label).
- `UsageService.GetUsage`, `GET /v1/usage?from=&to=&stream=` and the read-only MCP tool `usage.get`, with the new `usage:read` scope. Ranges are bounded to 366 days and default to the last 30 days.
- `usage.Service.Totals`: an organization's day and month-to-date totals, for the quota gate and billing. Policy behaviour is unchanged.
- DNS provider automation (ADR-016 addendum 2026-12-06, docs/DNS.md §2): customers connect the DNS provider that hosts a domain's zone (Cloudflare or Hetzner, through libdns) and Concord publishes the domain's DNS plan there. `DNSProviderService` in the Mail Core; REST `GET /v1/dns-providers`, `GET /v1/dns-connections`, `POST`/`GET`/`DELETE /v1/domains/{id}/dns-connection` and `POST /v1/domains/{id}/dns-connection/apply` (with a dry run); and the `domains.apply_dns` MCP tool (`dns:write`, dry run by default, confirmation before writing).
- Credentials are checked with one read call, sealed by the key manager and never returned or logged; provider failures surface only as a stable code (`dns_provider_error` in REST problems).
- Apply is idempotent and never deletes a record Concord does not own. SPF is merged into the existing record (refused as a conflict when there are several SPF records, `+all`, an invalid record, or more than 10 lookups); an existing DMARC record is kept; MX, MTA-STS and TLS-RPT are never written.
- Migration `00009_dns_provider_connections` adds `dns_provider_connections` under tenant row-level security.
- `CONCORD_DNS_PROVIDERS` (default `cloudflare,hetzner`) and `CONCORD_DNS_PROVIDER_TIMEOUT` (default `20s`).
- Message body retention (docs/COMPLIANCE.md §3). Migration `00010_body_purge` adds `organizations.tx_body_purge_days` (0 to 90, default 30), `messages.body_purged_at`, and `concord_list_purgeable_bodies`, a read-only cross-tenant function owned by `concord_platform`; `00011` adds the concurrent partial index it scans. `ports.RetentionStore` (memory and postgres drivers, with a contract suite) lists the due bodies and records a purge; `model.Message.BodyPurgedAt` reports it.
- Body purge job in the Mail Core (`CONCORD_BODY_PURGE`, `_INTERVAL`, `_BATCH`). Every replica may run it. Transactional bodies are purged after the organization's retention and marketing bodies after 90 days, once no recipient is queued or deferred, and every body after 90 days at most. Each body is deleted from the blob store before the message is marked, so a crash never orphans a body. Metrics: `concord_body_purge_total{stream}`, `concord_body_purge_failures_total` and `concord_body_purge_duration_seconds` (no organization label).
- Automatic DKIM key rotation (docs/DNS.md §2). The Mail Core's DKIM rotator starts a new RSA-2048 + Ed25519 key set (selector `c<yyyymmdd>`) for every active domain whose signing keys are 90 days old. The DNS plan publishes the pending set beside the active one, through the domain's DNS provider connection when there is one. Signing switches only after two lookups at least 2× TTL apart found every pending record. The old set stays published for 7 days, then its private keys are erased and an apply withdraws exactly its records. Every step is audited (`domain.dkim_rotation.start`, `.switch`, `.retire`). Configuration: `CONCORD_DKIM_ROTATION`, `_INTERVAL`, `_AFTER`, `_RETIRE_AFTER`. Metrics: `concord_dkim_rotations_total{step}`, `concord_dkim_rotation_failures_total{step}` and `concord_dkim_rotation_duration_seconds`.
- Manual DKIM rotation: `DomainService.RotateDKIM` (additive proto, with `DKIMKey` and `DKIMKeyStatus`), REST `POST /v1/domains/{id}/dkim/rotate` (`dns:write`, `Idempotency-Key` required, `202`), the MCP tool `domains.rotate_dkim` (write risk, always confirmed), and `Client.RotateDKIM` in `pkg/concord`.
- Migrations `00012_dkim_rotation` (rotation times on `dkim_keys`, a nullable sealed key for erased keys with a `CHECK`, and the read-only `concord_dkim_rotation_due` scan owned by `concord_platform`, which may read key metadata but never a key) and `00013_dkim_pending_index` (at most one pending key per domain and algorithm, built concurrently).
- RFC 8058 one-click unsubscribe (docs/DELIVERABILITY.md §4.6). With `CONCORD_UNSUBSCRIBE_SECRETS` and `CONCORD_UNSUBSCRIBE_BASE_URL`, the core adds `List-Unsubscribe: <https://…/u/{token}>` and `List-Unsubscribe-Post: List-Unsubscribe=One-Click` to marketing mail that has no `List-Unsubscribe`, before DKIM signing and with both headers in `h=`, signing each recipient's copy separately. Tokens are per recipient, sealed with AES-256-GCM, contain no address and rotate through a keyring (the first secret seals, all open).
- Edge role of concord-api (`concord-api --role=edge`, docs/API.md §10): `POST /u/{token}` unsubscribes the recipient (suppression with reason `unsubscribed` for the token's stream, an `unsubscribed` event and `email.unsubscribed` webhook, an audit entry; idempotent), `GET /u/{token}` only shows a confirmation page, and `https://mta-sts.<domain>/.well-known/mta-sts.txt` serves the MTA-STS policy of verified domains. Host routing, one uniform 404, strict security headers, a per-address rate limit (honoring `CONCORD_TRUSTED_PROXIES`) and a 4 KiB body limit.
- `EdgeService` (additive proto: `CheckUnsubscribeToken`, `Unsubscribe`, `GetMTASTSPolicy`), served only to the edge's service token `CONCORD_EDGE_TOKEN`.
- MTA-STS policies (docs/DNS.md "MTA-STS (as built)"): mode `testing` until `CONCORD_MTA_STS_ENFORCE_AFTER` (default 336h) after verification, then `enforce`; `mx` from `CONCORD_DNS_MX_HOSTS`; the `_mta-sts` TXT id in the DNS plan is a hash of the policy, and verification reports a stale id.
- Migration `00016_domain_lookup_by_name` adds `concord_domain_by_name`, a `SECURITY DEFINER` function owned by `concord_platform` that returns one domain by exact name for the MTA-STS host (`ports.DomainStore.LookupDomainByName`, memory and postgres drivers, contract suite).
- concord-api chart: an `edge` block (off by default) with its own Deployment, ServiceAccount, Service, HPA, PDB and NetworkPolicy (egress to the core only), and optional cert-manager Certificates (one per host) and Ingress. `scripts/helm-lint.sh` lints and renders every chart with each `ci/*.yaml` values file too, in preflight and `make helm-check`.
- Sending-reputation circuit breakers (docs/DELIVERABILITY.md §4.7) per organization stream and per sending-domain stream, fed by KumoMTA delivery results over a 5-minute and a 24-hour window. Hard bounces warn at 2% and trip above 4%, complaints warn at 0.05% and trip above 0.08%, each only on a minimum sample. An open breaker refuses sends with `SENDING_PAUSED` (`retry_after`, `breaker_scope`, `breaker_cause`), becomes half-open by itself after a cool-down (1 h, doubling per trip, at most 24 h) and sends at most 100 recipients an hour until 200 clean outcomes close it; the third trip in 7 days needs an operator's review. State is shared in Valkey with compare-and-swap transitions and fails closed. Every transition is audited (`circuit_breaker.<scope>.<verb>`), counted in `concord_reputation_breaker_transitions_total` (no organization label) and sent as the `sending.paused` or `sending.resumed` webhook.
- Volume anomaly detector: an organization whose hourly volume would pass `max(1000, 5 × its 7-day hourly p95)` is held for review (`volume_spike`).
- Egress IP inventory and warmup (docs/DELIVERABILITY.md §4.2). Migration `00017_egress_ips` adds the platform table `egress_ips` and its warmup decisions, reachable only through `SECURITY DEFINER` functions owned by `concord_platform`. The inventory is declared in the Helm value `egressInventory` (`CONCORD_EGRESS_INVENTORY_FILE`, example `deploy/kumomta/egress-inventory.json`) and synced by the core; production with the KumoMTA transport requires it. A new policy gate caps a pool whose IPs are all warming at the day's cap per ISP family (`RATE_LIMITED` until the next UTC midnight). Each UTC day every warming IP advances, holds or backs off one stage on its pool's results of the previous day (`concord_warmup_decisions_total`).
- `ReputationService.GetReputation` (additive proto), `GET /v1/reputation` (`analytics:read`) and the read-only MCP tool `deliverability.health` show an organization's breakers, recent outcome counts, this hour's volume against the anomaly limit, and the thresholds.
- Platform operator commands: `concord-core reputation reset` (close a breaker or release a volume hold, audited) and `concord-core egress list|sync|render -file egress|shaping` (inspect and sync the inventory, render KumoMTA's egress sources, pools and per-source warmup rates). Runbooks `breaker-tripped.md` and `ip-warmup.md`.
- `CONCORD_REPUTATION_BOUNCE_WARN`, `_BOUNCE_TRIP`, `_COMPLAINT_WARN`, `_COMPLAINT_TRIP`, `_MIN_ATTEMPTS`, `_MIN_DELIVERED`, `_COOLDOWN`, `_HALF_OPEN_HOURLY_LIMIT`, `_ANOMALY_MULTIPLIER` and `_ANOMALY_FLOOR`.

### Changed

- The ComplianceGate accepts marketing mail without `List-Unsubscribe` headers when the platform adds them (`CONCORD_UNSUBSCRIBE_*` set); a half-set or wrong header is still refused. A marketing message that reaches delivery without any header configuration is bounced instead of sent.
- `domain.Plan` takes the current time: the `_mta-sts` TXT carries the id of the policy in force.
- Delivery of a message whose body is gone (purged by the retention job, or missing from the blob store) bounces its pending recipients at once with the detail "message content expired before delivery", in the outbox relay and in `DeliveryService`, instead of "delivery retries exhausted".

### Security

- Console identity hardening from review: signing up again for an unconfirmed address keeps neither registrant's password (the account gets a random one and the mailbox a link to choose one) and ends what an earlier registrant set up (sessions, second factor); the first confirmation of an address ends every session and clears any second factor; TOTP needs a confirmed address; a password reset that confirms an address clears a second factor set up before it (account pre-hijacking). Sign-up, resend and reset issue tokens and send mail after answering, so the answer time does not reveal whether an address has an account. Invitation mail carries no inviter-controlled text and invitations are also limited per inviting user. An organization and its owner membership are created in one transaction (`concord_identity` may insert organizations). Role changes and removals re-check the actor's and the member's roles on the locked rows. Using an e-mailed or second-step token is limited per client address before a failure is recorded.
- `audit_logs` stays append-only. `00007` revokes `UPDATE`, `DELETE` and `TRUNCATE` on it from `concord_app` and `concord_platform`. An integration test checks the privileges and the refused statements, and a unit test fails any migration that grants a mutating privilege on `audit_logs`, or anything but `SELECT` on `usage_daily` to `concord_app`.

## [0.2.0] - 2026-12-05

### Added

- Valkey rate limiter (`CONCORD_RATELIMIT_DRIVER=valkey`, ADR-004): each check is one atomic Lua round trip (`EVALSHA` with `EVAL` fallback) over fixed-window counters under `rl:` keys that expire at their reset, so quotas hold across replicas. Configured by `CONCORD_VALKEY_URL`, `_POOL_SIZE`, `_TIMEOUT` and `_DIAL_TIMEOUT`; production requires TLS and a password. Failures fail closed within the call timeout, and a breaker refuses at once after repeated failures. `/readyz` reports Valkey as an advisory `ratelimit` check (`degraded`, not failing), because an outage refuses sends but must not pull the whole Mail Core out of service. The check runs the rate-limit script, so it also catches refused writes. URL query parameters other than `db` and `skip_verify` are refused (no Sentinel, Cluster or extra addresses). ADR-031 records the fixed-window, one-script-per-gate design.
- `/readyz` advisory checks (`health.Checker.RegisterAdvisory`): reported as `degraded` without failing readiness.
- `concord_ratelimit_decisions_total` (by driver and decision: allowed, denied, invalid, error) and `concord_ratelimit_check_duration_seconds`.
- Valkey 8 in the local compose stack; `concord-core` uses it for rate limits.
- NATS JetStream dispatch (`CONCORD_DISPATCH_DRIVER=nats`, ADR-004). The outbox relay publishes `{org, message id, stream}` to `CONCORD_TX` (`tx.instant.<org>`) or `CONCORD_MKT` (`mkt.batch.<org>.<campaign>`) with `Nats-Msg-Id` set to the message ID, and keeps the outbox entry until JetStream acknowledges it. The core creates or verifies the streams and the `CONCORD_DLQ` dead-letter stream at startup (`CONCORD_NATS_*`); production refuses memory storage, fewer than three replicas and unauthenticated connections.
- `DeliveryService.DeliverMessage`, a worker-only RPC that runs the core delivery path for one message idempotently and returns per-recipient outcome counts, whether to retry and whether the core gave up. It accepts only the service token `CONCORD_WORKER_TOKEN`, never tenant keys (THREAT_MODEL T26).
- `concord-worker` is a real service: per-organization JetStream pull consumers with fair share (bounded in-flight per organization, round-robin, transactional lane served before marketing), ack on success, delayed redelivery with doubling backoff, graceful drain on shutdown and readiness tied to the NATS connection. The worker decides when to give up, not the server's max-deliveries limit. A final attempt that ends without an answer from the core (core down, interrupted, crashed) is retried up to `CONCORD_WORKER_FINAL_RETRIES` times before the entry is dead-lettered, and an entry is terminated only once its copy is in `CONCORD_DLQ`. A slow organization's pull never holds up the others. It has a Helm chart and runs in the local compose stack with a NATS service.
- `concord-worker dlq-replay` publishes dead-lettered entries back to their lane, filtered by lane, reason and count, with a dry run.
- `DeliveryService` is served with its own write deadline (calls may take up to 5 minutes), so the server-wide 30-second write timeout does not cancel a slow delivery. The core stops the SMTP transaction ahead of the caller's deadline and records the outcome even after the caller has gone. The default `CONCORD_NATS_DUPLICATE_WINDOW` is 30 minutes, and anything not above the outbox lease plus poll interval is refused, so a relay replay after a lost outbox acknowledgement is dropped.

- Customer outbound webhooks. `WebhookService` in the Mail Core and the REST endpoints `POST /v1/webhooks`, `GET /v1/webhooks`, `DELETE /v1/webhooks/{id}`, `GET /v1/webhooks/{id}/deliveries` and `POST /v1/webhooks/deliveries/{id}/replay`, with the `webhook:read` and `webhook:write` scopes.
- Message events are queued as webhook deliveries in the same transaction as the event. A background dispatcher signs each delivery (`X-Concord-Signature`), posts it with a 10 s timeout, retries at 10 s, 1 min, 10 min, 1 h and 6 h, and moves deliveries still failing after 72 h to a dead-letter queue. It also disables endpoints that have failed for 72 h; replaying one of their deliveries enables them again.
- Endpoint URLs must be https on public addresses. The address is checked when the endpoint is created and again on every connection, and redirects are never followed. `CONCORD_WEBHOOK_ALLOW_INSECURE` relaxes this for local development and is refused in production.
- Migration `00002_webhooks` adds the `webhook_endpoints` and `webhook_deliveries` tables under tenant row-level security.
- `concord.VerifyWebhook` and webhook endpoint methods in the Go SDK.
- `domain.verified` and `domain.dns_degraded` webhooks, queued in the same transaction as the domain's status change.
- DNS drift reconciler in the Mail Core: pending domains are re-checked with backoff until they verify, active domains every 6 h; status transitions are audited and reported to a `DomainEvents` hook (ADR-016 addendum, docs/DNS.md §2).
- Sending from a `degraded_dns` domain is refused while its DKIM or return-path record is missing or wrong and allowed with a warning otherwise (including when a lookup failed temporarily).
- KumoMTA delivery: `CONCORD_TRANSPORT_DRIVER=kumomta` injects each recipient through KumoMTA's HTTP API with a signed VERP return path on `bounce.<verified domain>` (`CONCORD_VERP_SECRETS`) and tenant, pool and stream metadata for shaping. It is the next hop of both `inline` and `nats` dispatch. Only failures that prove KumoMTA did not take the message are retried; production requires https, credentials and `CONCORD_WORKER_TOKEN` (result ingestion).
- `DeliveryEventService.RecordDeliveryResults`, a service-only RPC authorized by the same `CONCORD_WORKER_TOKEN` as `DeliveryService` (one service token for both; enabled when `CONCORD_VERP_SECRETS` is set too): KumoMTA's delivery, deferral, bounce, expiration and feedback records become message events (and webhooks), bounces are classified by RFC 3463 status into hard, soft, block and policy, hard bounces are suppressed (platform-wide for invalid addresses) and complaints are suppressed for the tenant, idempotently and in one transaction per organization.
- concord-worker serves `POST /kumomta/events` for KumoMTA's log hook (`CONCORD_KUMO_HOOK_SECRET`, plus `CONCORD_KUMO_HOOK_SECRET_PREVIOUS` during a rotation) beside its queue consumers and relays the records to the core with its `CONCORD_CORE_URL` and `CONCORD_WORKER_TOKEN`.
- A recipient's status never moves back to an earlier stage (queued or deferred, then sent, then delivered, bounced or complained). A delivery result recorded before the dispatcher's own `sent` event is kept, and a KumoMTA deferral leaves the recipient with KumoMTA instead of making the outbox inject it again.
- `deploy/kumomta`: KumoMTA policy (`init.lua`), per-ISP `shaping.toml` and development egress pools; `make dev KUMO=1` runs KumoMTA and concord-worker in the local stack.

## [0.1.2] - 2026-12-05

### Fixed

- Release images get SLSA build provenance again: the attestation is built from the published image digests instead of failing on the list file.
- Pull requests that change only workflows, scripts or Markdown now run the checks for those files.

## [0.1.1] - 2026-12-05

### Fixed

- Release CLI archives are signed with a Sigstore bundle (`checksums.txt.sigstore.json`), which cosign v3 requires.
- Container images are published one service at a time and retried when the registry denies the first push of a new package, so every image of a release is published.
- Pull requests into `main` rehearse the CLI release and its signature before merging.

## [0.1.0] - 2026-12-05

### Added

- Mail Core contracts in `proto/concord/core/v1` (credentials, domains, suppressions, messages, audit) with generated ConnectRPC code.
- Ports for every replaceable part (stores, transactions, outbox, idempotency, dispatcher, key manager, DNS resolver, rate limiter, scanner) with shared contract test suites and in-memory drivers.
- Platform packages: configuration, structured logging with redaction, OpenTelemetry, health endpoints, graceful HTTP server lifecycle, and API key parsing.
- Service entry points in `cmd/` and the `concordctl` CLI skeleton.
- CI workflows, the git flow release check, and the tag-on-merge release pipeline.
- `BlobStore` port for raw message content, with a memory driver, contract suite and `CONCORD_BLOB_DRIVER`.
- Principal context helpers and the `Authenticator` interface for Mail Core RPC handlers.
- DKIM key storage on `DomainStore` (sealed private keys bound to their domain) and `rpc.ToConnect`, which maps every use-case error to a stable reason code.
- Identity in the Mail Core: Argon2id API keys for the live, test, SMTP and MCP kinds; domain registration with a DNS plan, verification and sealed RSA and Ed25519 DKIM keys; suppressions; audit events; organization bootstrap; and an authentication interceptor on every RPC.
- Sending: one policy pipeline for every entry point (sender alignment, suppressions, rate and quota limits, MCP budget, malware scan), MIME assembly, an idempotent intake through the outbox, DKIM signing, and SMTP relay delivery with retries and bounce handling.
- PostgreSQL drivers for every store and for message content, with row-level security on every tenant table and `concord-core migrate up`.
- `concord-core bootstrap`, which creates an organization and prints its first key once.
- Public REST API (`concord-api`) with problem+json errors, idempotency keys, per-key rate limits and an OpenAPI document at `/v1/openapi.json`.
- AI-agent access: one tool registry served over MCP (Streamable HTTP, `concord-mcp`), over REST at `/v1/tools`, and over stdio through `concordctl mcp`. Sends require confirmation above 10 recipients, and every call is audited.
- Authenticated SMTP submission (`concord-smtp`) on 587 with STARTTLS and 465 with implicit TLS, AUTH only after TLS, and per-IP lockout.
- Go SDK (`pkg/concord`), webhook signature verification (`pkg/webhook`), and examples in Go, Python, Node.js and curl.
- Local stack (`make dev`) with PostgreSQL, Mailpit and every service; Helm charts and Kyverno admission policies.
- `make preflight` (run by the pre-push hook) runs locally every CI check that matches the changed files; `scripts/e2e-local.sh` sends through REST, the tools endpoint, MCP and SMTP against a throwaway stack.

### Changed

- `pkg/concord.New` returns `(*Client, error)` so that an invalid configuration fails at construction.
- Container images keep their import path (`ko --preserve-import-paths`), matching the charts and image verification.

### Fixed

- The Go SDK no longer turns a very large `Retry-After` into a negative delay.
