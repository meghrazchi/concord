# REST API Guide

> Decisions: [ADR-013](./adr/ADR-013-separated-mail-core-and-api-first-contracts.md) · [ADR-012](./adr/ADR-012-observability-otel-and-production-b2b-features.md) · Contract summary: [PLAN.md §5.2](../PLAN.md#52-public-rest-api-apiconcordexamplev1-served-by-concord-api-openapi-generated) · Related: [SMTP.md](./SMTP.md) · [MCP_AND_TOOLS.md](./MCP_AND_TOOLS.md)

The REST API is served by `concord-api` at `https://api.concord.example/v1`. It is a thin adapter: every request is authenticated and executed by the Mail Core. The OpenAPI document is generated from `proto/concord/core/v1` and published at `/v1/openapi.json`; this guide explains the conventions and the main flows.

## 1. Authentication

```http
Authorization: Bearer concord_live_8f92a1…
```

| Key prefix | Use | Sends real mail |
| :--- | :--- | :--- |
| `concord_live_` | Production API key | Yes |
| `concord_test_` | Sandbox key ([§7](#7-sandbox)) | No |
| `concord_smtp_` | SMTP submission only ([SMTP.md](./SMTP.md)) | Yes |
| `concord_mcp_` | MCP and tool calling only | Yes, within its budget |
| `concord_oat_` | OAuth 2.1 access token of an MCP client, for `/mcp` only ([MCP_AND_TOOLS.md §6](./MCP_AND_TOOLS.md#6-oauth-21-authorization-as-built)); 1 h, bound to the MCP resource | Yes, within its grant's budget |

- A key belongs to one organization and carries scopes (`send:tx`, `send:mkt`, `mail:read`, `dns:read`, `inbox:read`, `inbox:write`, `inbox:credential`, …), an optional domain binding, and an optional `allowed_from` address.
- The secret is shown once at creation. Rotate by creating a second key, deploying it, and revoking the first; revocation takes effect at once on the replica that handled it and, through the NATS invalidation bus, within milliseconds on the others (at most 30 s if a message is lost; [runbook](./runbooks/credential-invalidation.md)).
- The console signs in with a session cookie ([§9](#9-console-endpoints)) and calls this API with it; see [the console session](#the-console-session) below. Integrations always use keys.
- `concord_ort_` (OAuth refresh token) and `concord_oac_` (authorization code) are never accepted as bearer tokens; `concord_oat_` access tokens are refused by the REST API and `/v1/tools`. OAuth clients (`ocl_…`) and grants (`ogr_…`) are identified by these prefixes in the console and the audit log.

### The console session

The organization console (`web/`) calls `/v1` with its `__Host-concord_session` cookie instead of a key. The rules are strict:

- **Console host only.** The cookie is accepted only when the request's `Host` is the console origin (`CONCORD_CONSOLE_ORIGIN`). On any other host it is ignored and the request needs a key. `/v1/tools` and `/console/v1` are not affected.
- **No mixing.** A request with an `Authorization` header is an API-key request, exactly as before; the cookie, the CSRF token and the `Origin` are then not looked at.
- **CSRF.** `POST`, `PUT`, `PATCH` and `DELETE` need an `Origin` header equal to the console origin and the `X-CSRF-Token` of the session (the value `GET /console/v1/session` returns). Otherwise: `403` `UNAUTHORIZED_SCOPE` with a `detail` that names the header. `GET` needs neither.
- **Organization and role.** The organization is one of the user's memberships: the console names it in `X-Concord-Org` (optional for a user with one membership, `400` `INVALID_ARGUMENT` when it is needed and missing, `404` when the user is not a member). It is never taken from the path or body. The member's role gives the scopes below; a route whose scope the role lacks is `403` `UNAUTHORIZED_SCOPE`. An expired, revoked or unknown session, and a suspended organization, is `401` `UNAUTHENTICATED`.
- **Same pipeline as a key.** Rate limits apply per address and per session (the plan's limits per organization apply as for a key); `Idempotency-Key` works the same; every send goes through the same policy. The audit log records the member as the actor (`user`), not a key.

| Role | Scopes the session gets |
| :--- | :--- |
| `owner`, `admin` | Every scope |
| `developer` | `send:tx`, `send:read`, `template:write`, `template:read`, `dns:read`, `dns:write`, `analytics:read`, `suppression:read`, `suppression:write`, `credential:write`, `webhook:read`, `webhook:write`, `member:read`, `usage:read`, `inbox:read`, `inbox:write`, `contact:read`, `contact:write`, `campaign:read`, `campaign:write`, `settings:read` |
| `marketer` | `send:mkt`, `send:read`, `template:write`, `template:read`, `campaign:draft`, `analytics:read`, `suppression:read`, `suppression:write`, `dns:read`, `member:read`, `usage:read`, `contact:read`, `contact:write`, `campaign:read`, `campaign:write` |
| `mailbox_user` | `mail:search`, `mail:read`, `mail:draft` |

The table is `roleScopes` in `internal/core/model/identity.go`, the one place that maps roles to scopes (the console's own member endpoints use it too).

A session is also subject to the organization's [access rules](#organization-access-rules).

### Organization access rules

Three settings ([§6f](#6f-settings)) say who may reach an organization. An organization's `owner` and `admin` change them (`PATCH /v1/settings/{key}`, or the console's Security page); Concord staff can override each one. The Mail Core enforces them. A change applies at once on the replica that made it and within 30 s on the others.

| Setting | Default | Effect |
| :--- | :--- | :--- |
| `security.mfa_required` | `true` | A console session without a second factor (passkey or authenticator app) reaches nothing of the organization: console endpoints, `/v1` with the session and OAuth consent answer `403` `MFA_REQUIRED`. The account itself stays usable, so the user can sign in and enroll a factor, which starts a session that passes. API, SMTP and MCP keys and OAuth tokens already issued are not affected |
| `security.sso_required` | `false` | Members other than owners need a session opened by [single sign-on](#single-sign-on-openid-connect), else `403` `SSO_REQUIRED`. Owners keep password and passkey sign-in, so a broken identity provider never locks the organization out |
| `security.ip_allowlist` | `any` | `any`, or up to 64 comma-separated addresses and CIDR prefixes. Console sessions and API, SMTP and MCP keys from elsewhere are refused with `403` `IP_NOT_ALLOWED` (SMTP answers an authentication failure). A request whose address is unknown is refused too |

- **Not covered by the allowlist:** mailbox app passwords (IMAP, webmail) and OAuth access tokens (the address they are used from is that of the agent's service). Revoke the grant to cut one off.
- **Which address.** The one the adapter sees: the TCP peer, or behind a trusted proxy the right-most untrusted `X-Forwarded-For` entry. Set `CONCORD_TRUSTED_PROXIES` on `concord-api` **and** `concord-mcp`; `concord-smtp` reads the PROXY header. Behind an unlisted proxy every request appears to come from the proxy.
- **Lockout protection.** A list that does not include the address the change comes from is refused (`400`). An owner whose session presented a second factor may still read and change settings (`/v1/settings`) from any address, to repair the list. Otherwise staff set an override to `any` (`concordctl admin settings override`, with a reason and a ticket).

## 2. Conventions

| Topic | Rule |
| :--- | :--- |
| Format | JSON, UTF-8. Timestamps are RFC 3339 UTC. IDs are prefixed strings (`msg_…`, `dom_…`) |
| Idempotency | `Idempotency-Key` header on every `POST` that creates or sends. The same key with the same body returns the original response for 24 h after the first request completed; with a different body it returns `409`. A request that crashes mid-flight stops blocking its key after at most 5 minutes |
| Pagination | `?limit=` (max 100) and `?cursor=`; the response has `next_cursor` or `null` |
| Rate limits | `RateLimit-Limit`, `RateLimit-Remaining`, `RateLimit-Reset` on every response; `429` adds `Retry-After` |
| Tracing | `X-Request-Id` on every response. Send `traceparent` to join your own trace |
| Versioning | `/v1` changes only for breaking changes. Deprecated endpoints send `Deprecation` and `Sunset` headers for at least 12 months |
| Enums | Response enums may gain values within `/v1` (for example a new DNS record `purpose`). Treat an unknown value as "other" rather than failing. Declare a response enum that is meant to grow with `x-extensible-enum`; a closed `enum` makes every addition a reviewed entry in `internal/httpapi/openapi-breaking-exceptions.txt`. The problem `reason` and the webhook event type already do (a new code or event type needs no entry) |
| Limits | 1 MB JSON body; 50 recipients per send call; 40 MB per attachment upload; 25 MB total message size by default |

### Errors

Errors are RFC 9457 problem documents. `reason` is stable and safe to branch on; `detail` is for people. The set of codes grows over time (the OpenAPI document declares them as `x-extensible-enum`, not a closed `enum`), so a client must treat a `reason` it does not know as a failure of the HTTP status's class and never fail to parse it.

```json
{
  "type": "https://docs.concord.example/errors/domain-not-aligned",
  "title": "Sender domain is not verified for this organization",
  "status": 422,
  "reason": "DOMAIN_NOT_ALIGNED",
  "detail": "Sender 'news@acme.io' is not on a verified domain. Verified domains: acme.com.",
  "request_id": "req_01JE…"
}
```

| HTTP | `reason` (examples) | Retry? |
| :--- | :--- | :--- |
| 400 | `INVALID_ARGUMENT`, `INVALID_RECIPIENT` | No |
| 401 / 403 | `UNAUTHENTICATED`, `UNAUTHORIZED_SCOPE`, `MFA_REQUIRED`, `SSO_REQUIRED`, `IP_NOT_ALLOWED` ([access rules](#organization-access-rules)), `SETTING_NOT_EDITABLE` (the catalog does not let organizations change the setting, or a staff override is in force) | No |
| 404 | `NOT_FOUND`, `TEMPLATE_NOT_FOUND` (no such template, or it has no published version) | No |
| 409 | `IDEMPOTENCY_CONFLICT`, `BILLING_BY_INVOICE` (the organization pays by invoice, so there is no Checkout; staff arrange it), `DOMAIN_IN_USE` (the domain still has mailboxes, aliases or inbound routes), `DOMAIN_ALREADY_VERIFIED` (the name is already a verified domain of an organization; it never says whose, and the answer is identical for every organization: open a dispute), `DISPUTE_STATE_CONFLICT` (staff only: the dispute is decided already or its evidence does not allow the decision), `SCHEDULE_STATE_CONFLICT` (a pause, resume or cancel the schedule's status does not allow), `CAMPAIGN_STATE_CONFLICT` (an edit, schedule, pause, resume or cancel the campaign's status does not allow), `LEASE_STALE` (internal: only concord-scheduler sees it) | No, change the state first |
| 413 | `MESSAGE_TOO_LARGE` (over the organization's message size limit, 25 MB by default) | No, reduce the size |
| 422 | `BILLING_NOT_ENABLED` (no billing provider or return URL is configured), `PLAN_NOT_PURCHASABLE` (the plan has no price for that interval in `plans.yaml`), `DOMAIN_NOT_VERIFIED`, `DOMAIN_NOT_ALIGNED`, `SETTING_OUT_OF_RANGE` (a setting value outside the plan's allowed range), `TRACKING_NOT_READY` (turning tracking on before `links.<domain>` is verified and its certificate installed), `TEMPLATE_INVALID` (the template source does not compile or renders unsafe HTML), `TEMPLATE_VARIABLE_MISSING` (a send did not give every variable the template needs), `SUPPRESSED`, `CONTENT_REJECTED`, `COMPLIANCE_MISSING`, `MALWARE_DETECTED`, `SPAM_SCORE_TOO_HIGH` | No, fix the request |
| 429 | `RATE_LIMITED`, `QUOTA_EXCEEDED`, `SENDING_PAUSED` | Yes, after `Retry-After` |
| 503 | `UNAVAILABLE` (for example, the scanner is failing closed) | Yes, with backoff |

`CONTENT_REJECTED` problems carry `content_rules`, the codes of the content rules the message breaks (never its content); `POST /v1/messages/lint` explains each rule and its fix ([§3](#3-sending), [DELIVERABILITY.md §3](./DELIVERABILITY.md#3-content-rules-policy-v2)). `SPAM_SCORE_TOO_HIGH` is the external (Rspamd) score of a probation organization's message.

`SENDING_PAUSED` problems also carry `retry_after` (seconds), `breaker_scope` (`organization`, `domain` or `volume`) and `breaker_cause` (`hard_bounce_rate`, `complaint_rate`, `volume_spike` or `operator`). A paused stream resumes by itself at a reduced rate after its cool-down; a hold for review (`volume`, or a third trip in 7 days) needs support ([§6a](#6a-sending-reputation)). A send over an IP warmup cap is `RATE_LIMITED` with `Retry-After` up to the next UTC midnight.

The same reason codes appear as SMTP replies and MCP tool errors ([DELIVERABILITY.md §2](./DELIVERABILITY.md#2-outbound-pre-send-policy-gates-blocking)).

## 3. Sending

```bash
curl -s https://api.concord.example/v1/send/transactional \
  -H "Authorization: Bearer $CONCORD_API_KEY" \
  -H "Idempotency-Key: order-1042-receipt" \
  -H "Content-Type: application/json" \
  -d '{
    "from": "billing@acme.com",
    "to": ["ana@example.org"],
    "template_slug": "receipt",
    "variables": {"order_id": "1042", "total": "49.00"},
    "tags": ["receipt"]
  }'
# 202 {"message_id":"msg_01JE…","status":"queued"}
```

- Use `template_slug` + `variables`, or `subject` with `text` and/or `html`. A `text` part is generated from `html` if you omit it.
- `202` means the message passed every policy gate and is durably queued. Delivery is asynchronous: follow it with webhooks or `GET /v1/messages/{id}/events`.
- Mixed results across recipients are reported per recipient in the response (`accepted[]`, `rejected[]` with reasons). Suppressed recipients do not fail the whole call; when no recipient can receive the message (every one is suppressed), the call is refused with `422 SUPPRESSED`.
- `tracking` (optional boolean) is the message's own choice about click and open tracking. `true` asks for it and is refused with `422 TRACKING_NOT_READY` unless the sending domain turned tracking on; `false` switches it off for this message. Without it a marketing message is tracked when the domain turned tracking on and a transactional message never is. Test keys never track. The choice is part of the idempotent request: replaying a key with a different `tracking` is `IDEMPOTENCY_CONFLICT`.
- Attachments: upload with `POST /v1/attachments` (streamed, scanned), then pass `attachment_ids`.
- Marketing mail is sent through campaigns, not this endpoint.

### Linting a draft

`POST /v1/messages/lint` scores a draft with the content rules applied to your organization, without sending, storing or counting anything. The body takes `from`, optional `to` and `cc`, `subject`, `text`, `html`, `headers` and `stream` (`transactional` by default); it needs the stream's send scope (`send:tx` or `send:mkt`) and no `Idempotency-Key`.

```bash
curl -s https://api.concord.example/v1/messages/lint \
  -H "Authorization: Bearer $CONCORD_API_KEY" -H "Content-Type: application/json" \
  -d '{"from":"billing@acme.com","subject":"Your receipt","html":"<p>Thanks!</p><a href=\"https://bit.ly/x\">Order</a>"}'
# 200 {"score":3,"verdict":"warn","warn_score":3,"reject_score":10,
#      "findings":[{"rule":"URL_SHORTENER","weight":3,"count":1,"summary":"…","fix":"…"}]}
```

`verdict` is what the send would get: `pass`, `warn` (sent with a warning) or `reject` (`CONTENT_REJECTED`). `reject_score` depends on the trust tier (5 on probation, 10 otherwise by default). `spam` (Rspamd score, symbols and verdict, possibly `unavailable`) is present only when the external scorer runs for your organization. The same check is `MessageService.LintMessage`, the MCP tool `messages.lint` and `Client.Lint` in `pkg/concord`.

## 3a. Scheduled sends

A schedule sends one message per recipient later, from a verified domain of your organization, on the transactional stream. Each message is sent when its run starts, through the same send path as `POST /v1/send/transactional`: suppression, policy gates, the domain's state and the sending budget all apply **then**, not when the schedule is created. A schedule that was valid when created can therefore be refused later (for example `SUPPRESSED` for a recipient who unsubscribed in between); the refusal is recorded on the schedule, never retried as a different message.

```bash
curl -s https://api.concord.example/v1/schedules \
  -H "Authorization: Bearer $CONCORD_API_KEY" \
  -H "Idempotency-Key: weekly-digest-1" \
  -H "Content-Type: application/json" \
  -d '{
    "domain_id": "dom_01JE…",
    "kind": "cron",
    "cron_expr": "0 9 * * 1",
    "timezone": "Europe/Berlin",
    "payload": {
      "from": "news@acme.com",
      "recipients": [{"email": "ana@example.org"}],
      "subject": "Your weekly digest",
      "text": "…"
    }
  }'
# 201 {"id":"sch_01JE…","kind":"cron","status":"active","next_run_at":"2026-12-21T08:00:00Z", …}
```

| Method and path | Scope | Description |
|---|---|---|
| `POST /v1/schedules` | `send:tx` | Create a schedule. `Idempotency-Key` is required; a retry with the same key and body returns the same schedule. |
| `GET /v1/schedules` | `send:read` | List the organization's schedules, newest first (`limit`, `cursor`; `next_cursor` in the page). Message content is included only by `GET /v1/schedules/{id}`. |
| `GET /v1/schedules/{id}` | `send:read` | One schedule with its payload and, for `recipient_tz`, its time zone slots. |
| `POST /v1/schedules/{id}/pause` | `send:tx` | Stop future runs. A run that is in flight is fenced: it stops sending at its next step. Pausing a paused schedule returns it unchanged. |
| `POST /v1/schedules/{id}/resume` | `send:tx` | Continue. A paused `one_off` or `recipient_tz` schedule more than one hour overdue is refused with `SCHEDULE_STATE_CONFLICT` (sending old mail late is a surprise); create a new one instead. A `cron` schedule resumes at its next slot. |
| `DELETE /v1/schedules/{id}` | `send:tx` | Cancel. Answers `200` with the schedule (`status: canceled`); canceling a canceled or completed schedule returns it unchanged. |

**Kinds.** `one_off` sends once at `run_at` (an RFC 3339 instant, at most five minutes in the past and at most 366 days ahead). `cron` sends at every match of the five-field `cron_expr` (minute, hour, day of month, month, day of week) evaluated in `timezone`; descriptors such as `@daily` or `@every` and a `TZ=` prefix are refused, because the zone is its own field. `recipient_tz` sends once per recipient time zone when `local_run_at` (`2026-12-20T09:00:00`, no offset) arrives there: each recipient has an optional `timezone` (IANA name) and falls back to the schedule's `timezone` (default `UTC`).

**Time zones.** Wall-clock times are evaluated in the IANA zone, so daylight saving time is handled by fixed rules: a local time that happens twice (clocks go back) runs once, at its first occurrence; a local time that does not exist (clocks go forward) runs at the same distance after the clock change as it was past the missing hour (02:30 on a night that jumps from 02:00 to 03:00 runs at 03:30). A `recipient_tz` schedule has one slot per zone and closes each slot after its run, so a zone is never sent twice. If the local time has already passed in any recipient's zone when you create it (beyond the five-minute grace), the whole schedule is refused with `INVALID_ARGUMENT` on `local_run_at`: no recipient is ever sent at a surprising hour.

**Limits.** At most 100 recipients per schedule, without duplicates, and at most 500 unfinished (`active`, `running` or `paused`) schedules per organization (`INVALID_ARGUMENT` beyond that). `payload` takes `from`, `recipients[]`, `subject` with `text` and/or `html`, `tags` and `tracking` like the send endpoint. `template_slug` with `variables` replaces `subject`, `text` and `html`: the schedule sends the template's published version, rendered by the normal send path when each run starts (so every recipient gets one rendered message through every policy gate, and a template edited and republished before the run is what is sent). `variables` is one object for every recipient (at most 16 KiB); per-recipient variables are not supported. At creation the template must exist, have a published version, be a transactional (or `all`-stream) template and the variables must cover what it needs; otherwise the create is refused with `TEMPLATE_NOT_FOUND`, `TEMPLATE_INVALID` or `TEMPLATE_VARIABLE_MISSING`. A template named in another organization is `TEMPLATE_NOT_FOUND`. If the template is unpublished or deleted before a run, every message of that run is refused: `last_run_outcome` is `failed` with `last_run_reason` `TEMPLATE_NOT_FOUND`, the run is not retried, and a `cron` schedule tries again at its next match.

**Runs and failures.** `status` is `active`, `running` (leased to a scheduler), `paused`, `completed` or `canceled`. After each run `last_run_outcome` is `sent` (every message accepted), `partial`, `failed` (every message refused by a gate; `last_run_reason` names the first reason) or `abandoned`. A run whose send path was unavailable is retried; after five attempts it is `abandoned` and a `cron` schedule moves on to its next slot. A scheduler that crashes or stalls loses its lease after two minutes and another replica continues; the per-recipient idempotency key of a run is derived from the schedule, the due time and the recipient, so a retried run never duplicates a message. `LEASE_STALE` is the internal answer that stops a replaced scheduler; customers never see it.

## 4. Domains

1. `POST /v1/domains` `{"name":"acme.com"}` → status `pending`.
2. Either connect a DNS provider (`POST /v1/domains/{id}/dns-connection`) so Concord publishes the records, or read `GET /v1/domains/{id}/dns-plan` and publish them yourself.
3. Verification runs automatically; `POST /v1/domains/{id}/verify` forces a check. The domain becomes `active` when ownership, SPF, DKIM, DMARC, and the return path verify.

Details and the full record list are in [DNS.md](./DNS.md).

A name that another organization has already **verified** is refused: `POST /v1/domains` answers `409 DOMAIN_ALREADY_VERIFIED`, identically whoever has it. A name another organization added but **never verified** is accepted: you get a pending domain of your own with its own token, and when its ownership record verifies the name is yours and the first organization is told ([DNS.md, Domain claiming](./DNS.md#domain-claiming-as-built)). A domain that never becomes `active` within seven days is released (deleted; the owner gets the `domain.released` webhook). The domain object carries `ownership_inherited` (a verified parent domain of your organization satisfies the ownership record) and `paused_reason` (`ownership_lost` when Concord paused the domain because its ownership record was missing for 72 hours; resume it with `PATCH` and `{"paused": false}`).

| Endpoint | Scope | Notes |
| :--- | :--- | :--- |
| `POST /v1/domain-disputes` | `dns:write`, key not bound to a domain | `{"name":"acme.com","contact":"how staff reach you"}`; `201` with `{"id":"dsp_…","name","status":"open","created_at","resolved_at","record"}`. `record` is the ownership record (TXT at `_concord.<name>` with a fresh token; the CNAME form works too) to publish as evidence. Concord staff decide ([OPERATIONS.md](./OPERATIONS.md#resolving-a-domain-dispute-as-built)); `status` becomes `transferred` or `rejected`. The answer is the same for a verified, an unverified and an unknown name. Repeating it for a name with an open dispute returns that dispute; `400 INVALID_ARGUMENT` for a bad name or contact, a name that is already your domain, or ten open disputes. Go SDK `OpenDomainDispute`, `concordctl domains dispute`, tool `domains.dispute_open` |

Pause, resume, switch the DKIM mode of, and delete a domain:

| Endpoint | Scope | Notes |
| :--- | :--- | :--- |
| `PATCH /v1/domains/{id}` | `dns:write` | `{"paused": true}` stops sending from the domain; `{"paused": false}` sets it `pending` and verifies it again. `{"dkim_mode": "delegated"}` switches the DKIM records to CNAMEs into Concord's `_dk` zone, `"direct"` back to TXT records ([DNS.md](./DNS.md#cname-delegated-dkim-as-built)); the DNS plan changes at once, and `400 INVALID_ARGUMENT` answers `delegated` on a platform without a `_dk` zone. `{"tracking_enabled": true}` turns on click and open tracking for the domain ([DELIVERABILITY.md §4.10](./DELIVERABILITY.md#410-click-and-open-tracking-opt-in)): it needs the optional `links.<domain>` CNAME of the DNS plan verified and its certificate installed (the platform issues it by itself a few minutes after the CNAME verifies), otherwise `422 TRACKING_NOT_READY`; `false` always works. The domain object carries `tracking_enabled` and `tracking_certificate_ready`, both `false` by default. `{"bimi_logo_url": "https://…/logo.svg", "bimi_certificate_url": "https://…/vmc.pem"}` sets the BIMI logo (SVG Tiny PS) and the optional VMC or CMC certificate; an empty string removes one, and removing the logo removes the certificate. Both must be https URLs of at most 1024 characters on a public host name, without quotes, semicolons, port or fragment, otherwise `400 INVALID_ARGUMENT` names the field; Concord never fetches them. The domain object carries `bimi_logo_url` and `bimi_certificate_url` (empty when not set). The DNS plan has the `bimi` record (`default._bimi.<domain>`) only while the domain's DMARC is enforced, and `bimi_notice` of `GET /v1/domains/{id}/dns-plan` says why it is missing ([DNS.md](./DNS.md#bimi-as-built)). `paused`, `dkim_mode`, `tracking_enabled`, `bimi_logo_url` and `bimi_certificate_url` are the only fields a customer can change; send at least one. Repeating the same value changes nothing. `403` for a `suspended` domain (suspension is a staff action) |
| `DELETE /v1/domains/{id}` | `dns:write` | `204`. Revokes every API key bound to the domain, removes the domain and its DKIM keys, and is audited (`domain.delete`). `409 DOMAIN_IN_USE` while the domain still has mailboxes, aliases or inbound routes: delete those first. Records already published in the customer's DNS zone are not removed ([DNS.md](./DNS.md)) |

DKIM keys rotate automatically every 90 days ([DNS.md §2](./DNS.md#dkim-rotation-automatic-zero-downtime)). To rotate now, for example after a suspected key leak:

| Endpoint | Scope | Notes |
| :--- | :--- | :--- |
| `POST /v1/domains/{id}/dkim/rotate` | `dns:write` | No body; `Idempotency-Key` required; `202` with `{"domain", "dkim_keys", "records"}`: the keys (selector, algorithm, `status` `pending`/`active`/`retired`, times; never key material) and the DNS plan with the new pending records. Signing switches once those records are published. `409 ALREADY_EXISTS` while a rotation is pending, `422 DOMAIN_NOT_VERIFIED` for a `pending` or `suspended` domain, `503` when the rotator is disabled |

### DNS provider connections

| Endpoint | Scope | Notes |
| :--- | :--- | :--- |
| `GET /v1/dns-providers` | `dns:read` | Enabled providers and the credential fields each needs |
| `POST /v1/domains/{id}/dns-connection` | `dns:write` | `{"provider":"cloudflare","zone":"acme.com","credentials":{"api_token":"…"}}`; `Idempotency-Key` required; `201`. The token is checked with one read call, then stored encrypted. `zone` is optional (defaults to the registrable domain). `409` when the domain already has a connection |
| `GET /v1/domains/{id}/dns-connection` | `dns:read` | The connection: provider, zone, `status` (`active`, `failing`), `last_error`, `last_applied_at`. Never the credentials |
| `GET /v1/dns-connections` | `dns:read` | All connections, paginated |
| `DELETE /v1/domains/{id}/dns-connection` | `dns:write` | `204`; deletes the stored credentials, leaves published records in place |
| `POST /v1/domains/{id}/dns-connection/apply` | `dns:write` | Optional body `{"dry_run":true}`. Returns one change per record (`create`, `update`, `unchanged`, `conflict` with a `detail` to fix by hand, `skip` for MX, MTA-STS and TLS-RPT) and, after a real apply, the verification checks |

Credentials are write-only: no response, log or error ever contains them. Provider failures are problems with an extra `dns_provider_error` field (`auth_failed`, `zone_not_found`, `change_rejected`, `partially_applied` → 400; `rate_limited` → 429; `timeout`, `provider_unavailable`, `change_incomplete` → 503); the provider's own error text is never returned. Apply rules (SPF merge, owned records, conflicts) are in [DNS.md §2](./DNS.md#provider-api-libdns).

### Inbound mail, mailboxes and aliases

A verified domain can receive mail. Mailboxes, aliases and routes live under their domain; reading needs `inbox:read`, changing needs `inbox:write`. Inbound mail must be enabled on the domain before mailboxes, aliases or routes are created on it (`400 INVALID_ARGUMENT` otherwise), and an address is unique across the domain's mailboxes, aliases and catch-all. Creating anything needs an `Idempotency-Key`; on a `PATCH` it is optional. How mail is delivered, stored and searched is in [INBOX.md](./INBOX.md).

| Endpoint | Scope | Notes |
| :--- | :--- | :--- |
| `GET /v1/domains/{id}/inbound` | `inbox:read` | `{"domain_id","enabled","shard","updated_at"}` |
| `PATCH /v1/domains/{id}/inbound` | `inbox:write` | `{"enabled":true}` turns inbound mail on; `422 DOMAIN_NOT_VERIFIED` unless the domain is verified (`active` or `degraded_dns`). Publish the MX records from the DNS plan before you enable it |
| `POST /v1/domains/{id}/mailboxes` | `inbox:write` | `{"local_part":"ana","quota_bytes":5368709120,"owner_user_id":"usr_…"}`; `quota_bytes` is 1 MiB to 1 TiB (`0` or absent means the plan's `mailboxes.storage_bytes`, 10 GiB for an organization without a plan), `owner_user_id` is optional. `201`. The mailbox starts with `status` `provisioning` and becomes `active` once the mail server has it, or `failed` with a `status_reason` (retried automatically). `409 ALREADY_EXISTS` when a mailbox or alias already has the address; `429 QUOTA_EXCEEDED` (details `key` `mailboxes.max_count` and `limit`) when the organization already has as many mailboxes as its plan allows; an organization without a plan has no limit |
| `GET /v1/domains/{id}/mailboxes` | `inbox:read` | List mailboxes, newest first (`limit`, `cursor`) |
| `GET /v1/domains/{id}/mailboxes/{mailbox_id}` | `inbox:read` | One mailbox |
| `PATCH /v1/domains/{id}/mailboxes/{mailbox_id}` | `inbox:write` | Any of `quota_bytes`, `active`, `owner_user_id` (`""` clears the owner), `retention_days` (0 to 3650, `0` keeps mail; concord-inbox deletes older mail from the mail server and the search index); only the fields you send change |
| `DELETE /v1/domains/{id}/mailboxes/{mailbox_id}` | `inbox:write` | `204`; deletes the mailbox and its stored mail ([INBOX.md §9](./INBOX.md#9-retention-and-deletion)) |
| `POST /v1/domains/{id}/mailboxes/{mailbox_id}/data-requests` | `inbox:write` | `{"kind":"erase"}` deletes every message of the mailbox from the mail server and the search index (the mailbox stays); `{"kind":"export"}` writes them into one mbox file. `202` with a `pending` request; a request of the same kind that is still pending is returned instead. `Idempotency-Key` optional ([COMPLIANCE.md](./COMPLIANCE.md#mailbox-retention-erasure-and-export)) |
| `GET /v1/domains/{id}/mailboxes/{mailbox_id}/data-requests` | `inbox:read` | List the mailbox's requests, newest first (`limit`, `cursor`) |
| `GET /v1/domains/{id}/mailboxes/{mailbox_id}/data-requests/{request_id}` | `inbox:read` | `status` is `pending`, `completed`, `failed` (`failure_code` `mailbox_missing` or `export_failed`) or `expired`; a completed export carries `message_count`, `size_bytes`, a signed `download_url` and `expires_at` (24 hours). The URL is a bearer credential: do not log or share it |
| `POST /v1/domains/{id}/mailboxes/{mailbox_id}/app-passwords` | `inbox:credential` | `{"label":"Pixel 9"}` (1 to 64 characters). `201` with `{"app_password":{...},"secret":"..."}`; the secret is shown once (a retry with the same `Idempotency-Key` returns it again). `429 QUOTA_EXCEEDED` at 20 active passwords ([INBOX.md §3](./INBOX.md#app-passwords)) |
| `GET /v1/domains/{id}/mailboxes/{mailbox_id}/app-passwords` | `inbox:read` | List app passwords, newest first (`limit`, `cursor`); never a secret or hash |
| `DELETE /v1/domains/{id}/mailboxes/{mailbox_id}/app-passwords/{app_password_id}` | `inbox:credential` | Revokes it; returns the app password with `revoked_at`. Revoking twice is not an error |
| `PUT /v1/domains/{id}/mailboxes/{mailbox_id}/shares/{grantee_mailbox_id}` | `inbox:write` | `{"rights":"read"}` or `{"rights":"read_write"}`: lets the grantee mailbox of the same domain open this one, or changes the rights of an existing grant (idempotent). `200` with the share (`mailbox_id`, `grantee_mailbox_id`, `rights`, `created_at`). `404` for a mailbox of another domain or organization, `400` for itself, `429 QUOTA_EXCEEDED` at 50 grants per shared mailbox or 50 shared mailboxes per grantee ([INBOX.md](./INBOX.md#shared-mailboxes)) |
| `GET /v1/domains/{id}/mailboxes/{mailbox_id}/shares` | `inbox:read` | List who may open the mailbox (at most 50, one page) |
| `DELETE /v1/domains/{id}/mailboxes/{mailbox_id}/shares/{grantee_mailbox_id}` | `inbox:write` | Revokes the grant; `204`. `404` when there is none. The webmail proxy stops serving it within 30 seconds |
| `POST /v1/domains/{id}/aliases` | `inbox:write` | `{"local_part":"sales","targets":["ana@acme.com"]}`; 1 to 20 targets, each a mailbox of your organization. `local_part` `"*"` is the domain's catch-all. `201` |
| `GET /v1/domains/{id}/aliases` | `inbox:read` | List aliases, newest first (`limit`, `cursor`) |
| `DELETE /v1/domains/{id}/aliases/{alias_id}` | `inbox:write` | `204` |

### Mail search

| Endpoint | Scope | Notes |
| :--- | :--- | :--- |
| `GET /v1/mail/search?q=…` | `mail:search` | Searches the mail delivered to the active mailboxes of your organization that the credential may read (a domain-bound key: its domain's; an OAuth user: the mailboxes they own). `q` is the [search language](./INBOX.md#7-search) (words, `"phrases"`, `from:`, `to:`, `subject:`, `in:`, `has:attachment`, `is:unread`, `after:`, `larger:`, `OR`, `-`, parentheses); empty lists the newest mail. `limit` (1 to 100, default 50) and `cursor` page through the first 1,000 results; a cursor is valid only for the same `q`. Returns `{"data":[{"mailbox_id","message_id","thread_id","folder","from_name","from_address","subject","received_at","unread","starred","has_attachment","size_bytes"}],"next_cursor","estimated_total"}`; message bodies are never returned. `400 INVALID_ARGUMENT` with `field` `query` and a `detail` that names the problem and its position for a malformed query, `403 UNAUTHORIZED_SCOPE` without the scope, `503 UNAVAILABLE` while the search engine is down or not configured |

The console's webmail page calls this endpoint with the console session, so it searches the mailboxes the signed-in member owns, not the mailbox the page is signed in to with an app password. A hit's `message_id` is the search index's own ID, not a JMAP email ID, so the results are a list and do not open the message.

### Webmail JMAP

`MailScanService.ScanMessage` (ConnectRPC only, no REST route) scans a raw message for malware for `concordctl mailbox import`: a client stream of chunks of at most 1 MiB, up to the message limit (25 MiB), answered with `SCAN_VERDICT_CLEAN`, `SCAN_VERDICT_INFECTED` (with the `signature`) or `SCAN_VERDICT_UNAVAILABLE` when the scanner cannot answer. Only a mailbox app password may call it (bearer `concord_mbx_...`, the same token concord-smtp forwards); a tenant key gets `UNAUTHORIZED_SCOPE`. Failures: `MESSAGE_TOO_LARGE`, `INVALID_ARGUMENT` (empty message), `RATE_LIMITED` (600 scans per minute per mailbox and 3000 per organization by default, with `retry_after`), `UNAVAILABLE`. Nothing is stored or logged. See [MAILBOX_IMPORT.md](./MAILBOX_IMPORT.md#virus-scan).

`concord-api` also serves the JMAP proxy of the webmail under `/jmap` (when `CONCORD_WEBMAIL_STALWART_URL` is set): `GET /jmap/session`, `POST /jmap/api`, `GET /jmap/download/{account_id}/{blob_id}/{name}`, `GET /.well-known/jmap`, and `501` placeholders for upload and event source. It is the one part of the API that does not use `Authorization: Bearer`: a client signs in with HTTP Basic, the mailbox address and one of its app passwords, and gets access to that mailbox's JMAP only (the core refuses the same credential on every other endpoint). The bodies are JMAP (RFC 8620, 8621), not Concord JSON; failures are `problem+json` with the usual reasons (`UNAUTHENTICATED` with `WWW-Authenticate: Basic`, `UNAUTHORIZED_SCOPE` for a request that names another account, `MESSAGE_TOO_LARGE`, `RATE_LIMITED`, `UNAVAILABLE`). Details, limits and what is refused: [INBOX.md, The JMAP proxy](./INBOX.md#the-jmap-proxy).

### Inbound routes

An inbound route posts mail for matching addresses to your HTTPS endpoint instead of storing it in a mailbox ([INBOX.md §5](./INBOX.md#5-inbound-routes-mail-to-webhook)). The pattern matches the local part and may contain one `*`:

```bash
curl -X POST https://api.concord.example/v1/domains/dom_01JE…/inbound-routes \
  -H "Authorization: Bearer $CONCORD_API_KEY" \
  -H "Idempotency-Key: route-replies-v1" \
  -H "Content-Type: application/json" \
  -d '{"match_pattern":"reply+*","webhook_url":"https://app.acme.com/hooks/mail","strip_replies":true}'
# 201 {"route":{"id":"rte_01JE…","domain_id":"dom_01JE…","match_pattern":"reply+*",
#      "webhook_url":"https://app.acme.com/hooks/mail","strip_replies":true,"created_at":"…"},
#      "signing_secret":"whsec_…"}
```

| Endpoint | Scope | Notes |
| :--- | :--- | :--- |
| `POST /v1/domains/{id}/inbound-routes` | `inbox:write` | `match_pattern` (at most 64 characters), `webhook_url` (https, public addresses only), optional `strip_replies`. `201` with the route and its `signing_secret`, shown only now (and in an idempotent replay of the same request) |
| `GET /v1/domains/{id}/inbound-routes` | `inbox:read` | List routes, newest first (`limit`, `cursor`). Never the secret |
| `GET /v1/domains/{id}/inbound-routes/{route_id}` | `inbox:read` | One route. Never the secret |
| `DELETE /v1/domains/{id}/inbound-routes/{route_id}` | `inbox:write` | `204`; matching mail is no longer posted |

Deliveries are signed with the route's secret exactly like other webhooks (`X-Concord-Signature`, [§5](#5-webhooks)); verify them with `VerifyWebhook`. To change a route's URL or pattern, create the new route, move your receiver to its secret, then delete the old one.

## 5. Webhooks

Register an endpoint with `POST /v1/webhooks` (scope `webhook:write`, `Idempotency-Key` required):

```json
{ "url": "https://hooks.example.com/concord", "events": ["email.delivered", "email.bounced"] }
```

The `201` response holds the `endpoint` and its `signing_secret` (`whsec_...`). The secret is shown only once; a retry with the same `Idempotency-Key` returns it again. An organization can have at most 20 endpoints.

| Endpoint | Scope | Purpose |
| :--- | :--- | :--- |
| `POST /v1/webhooks` | `webhook:write` | Register an endpoint |
| `GET /v1/webhooks` | `webhook:read` | List endpoints, newest first (`limit`, `cursor`) |
| `DELETE /v1/webhooks/{id}` | `webhook:write` | Delete an endpoint and its deliveries (`204`) |
| `GET /v1/webhooks/{id}/deliveries` | `webhook:read` | List an endpoint's deliveries with `status` (`pending`, `retrying`, `delivered`, `dlq`), `attempts`, `last_http_code` and `next_retry_at` |
| `POST /v1/webhooks/deliveries/{id}/replay` | `webhook:write` | Queue the same event again as a new delivery (`202`, `Idempotency-Key` required); enables a disabled endpoint again |

Every delivery is a `POST` with a JSON body and these headers:

```http
Content-Type: application/json
User-Agent: Concord-Webhooks/1
X-Concord-Signature: t=1767225600,v1=5257a869e7ecebeda32affa62cdca3fa51cad7e77a0e56ff536d0ce8e108d8bd
X-Concord-Event-Id: evt_01JE…
X-Concord-Event-Type: email.delivered
X-Concord-Delivery-Id: whd_01JE…
```

```json
{
  "id": "evt_01JE…",
  "type": "email.delivered",
  "version": "2026-12-01",
  "created_at": "2026-12-01T10:00:00Z",
  "data": { "message_id": "msg_01JE…", "recipient": "user@example.org", "smtp_code": 250, "detail": "2.0.0 OK" }
}
```

Verify: compute `HMAC-SHA256(secret, t + "." + raw_body)`, using the whole `whsec_...` string as the key. Compare it in constant time with `v1`, and reject timestamps more than 5 minutes away. The Go SDK does this with `concord.VerifyWebhook(secret, header, body, time.Now(), 0)`; `pkg/webhook.Middleware` wraps it for `net/http`. Delivery is at least once: de-duplicate with `X-Concord-Event-Id`. It stays the same across retries and replays, while `X-Concord-Delivery-Id` changes on a replay. The event ID is the one returned by `GET /v1/messages/{id}/events`.

| Event | When |
| :--- | :--- |
| `email.queued`, `email.sent`, `email.delivered` | Accepted, handed to the remote server, accepted by the remote server |
| `email.deferred`, `email.bounced` | Temporary failure (will retry); permanent failure (address suppressed if hard) |
| `email.complained`, `email.unsubscribed` | Feedback-loop complaint; one-click or link unsubscribe |
| `email.opened`, `email.clicked` | Tracking events of a domain that turned tracking on. `data.detail` is `class=human`, `class=likely_bot` or `class=prefetch` (and, for a click, `link=<n>`, the position of the link): a `likely_bot` or `prefetch` open is a machine open, such as Apple Mail Privacy Protection or a link scanner, so do not read it as a person reading the message. The same events are in `GET /v1/messages/{id}/events`. No address of the client, no User-Agent and no URL is in them |
| `email.inbound_parsed` | An inbound route matched ([INBOX.md](./INBOX.md)) |
| `domain.verified`, `domain.dns_degraded` | A domain became active (first verification or recovery from drift); a required DNS record stopped matching. `data` has `domain_id`, `domain`, `status` and `previous_status` |
| `domain.released`, `domain.taken_over`, `domain.ownership_lost` | A domain that never became active was released (deleted) after seven days; another organization proved ownership of the name and took it over, or staff moved it by deciding a dispute; an active domain was paused because its ownership record was missing for 72 hours. `data` has `domain_id` and `domain` and, for the first two, `reason` (`released`, `taken_over` or `transferred`); `domain.ownership_lost` also has `status` and `previous_status` as `domain.verified` does. No event names another organization |
| `sending.paused`, `sending.resumed` | A circuit breaker opened (sending refused), or left the open state (half-open at a reduced rate, or reset by an operator). `data` has `scope`, `state`, `previous_state`, `cause`, `review_required`, `stream` (not for a volume hold), `domain_id` (domain scope) and, for a pause that ends by itself, `cooldown_until` |

Message events are delivered as soon as the core records them. The tracking, inbound, domain and sending events can be subscribed to now, and are delivered once their producers exist.

- Respond with any `2xx` within 10 s. Redirects are not followed and count as failures. Other responses and timeouts are retried 10 s, 1 min, 10 min, 1 h and then every 6 h after each failed attempt. A delivery still failing 72 h after it was created moves to the dead-letter queue (`dlq`). You can replay it once the receiver is fixed.
- Endpoint URLs must be `https` without credentials or a fragment. The host must resolve only to public addresses: loopback, private, link-local (including cloud metadata), CGNAT, multicast and reserved IPv4 and IPv6 ranges are refused. Concord checks this when the endpoint is created, and again on every connection, so a host cannot later re-point to an internal address.
- An endpoint whose deliveries keep failing for 72 h is disabled (`active: false`, `disabled_reason`). Its queued deliveries move to the dead-letter queue, and new events are no longer queued for it. Events that occur while it is disabled are not kept. Once the receiver is fixed, replay a dead-lettered delivery: the replay enables the endpoint again (`active: true`, a fresh 72 h window) and new events are queued for it from then on. Replay each delivery you still need.

## 6. Usage

`GET /v1/usage?from=2026-11-01&to=2026-11-30&stream=transactional` (scope `usage:read`) returns the organization's metered usage per UTC day and stream, plus totals for the range:

```json
{
  "from": "2026-11-01", "to": "2026-11-30", "stream": "transactional",
  "data": [
    { "date": "2026-11-03", "stream": "transactional", "messages": 120, "accepted": 131, "rejected": 2, "suppressed": 1,
      "size_bytes": 2350112, "sent": 131, "delivered": 127, "deferred": 6, "bounced": 4, "complained": 0 }
  ],
  "totals": { "messages": 120, "accepted": 131, "rejected": 2, "suppressed": 1, "size_bytes": 2350112,
              "sent": 131, "delivered": 127, "deferred": 6, "bounced": 4, "complained": 0 }
}
```

- `from` and `to` are inclusive UTC days (`YYYY-MM-DD`). Without `to` the range ends today; without `from` it spans 30 days. A range may cover at most 366 days, so the response is not paginated. `stream` is optional (`transactional` or `marketing`).
- `accepted`, `rejected` and `suppressed` count recipients at intake; `accepted` is the unit of the daily send quota. `sent`, `delivered`, `deferred`, `bounced` and `complained` count delivery events, so a recipient deferred twice adds 2 to `deferred`. Intake counts fall on the day the message was accepted, delivery events on the day they happened.
- Sandbox traffic (`concord_test_` keys, [§7](#7-sandbox)) is not usage: it never appears here and never counts toward quotas or invoices.
- Days without traffic are omitted. The figures are the durable usage record ([ADR-027](./adr/ADR-027-usage-metering-and-billing-boundary.md)); they trail live traffic by about one minute.

**Plan and limits.** Every organization has a plan whose limits the quota gate enforces ([ADR-027](./adr/ADR-027-usage-metering-and-billing-boundary.md) addendum). A send that would exceed the daily send limit (recipients per UTC day across streams) is refused with `QUOTA_EXCEEDED` (HTTP 429, `Retry-After`; the problem details carry `plan` and `limit`). The ConnectRPC method `UsageService.GetPlanLimits` (scope `usage:read`) returns the plan name, its limits (`daily_sends`, `mailboxes`, `storage_bytes`, `mcp_hourly_budget`, `max_body_retention_days`) and `accepted_today` and `accepted_month_to_date`. Mailbox and storage limits are reported there; they are not enforced yet. A REST route, an SDK method and an MCP tool for it follow the SDK release.

The MCP tool `usage.get` returns the same report ([MCP_AND_TOOLS.md §3](./MCP_AND_TOOLS.md#3-tool-catalog)).

## 6a. Sending reputation

`GET /v1/reputation` (scope `analytics:read`) returns the organization's circuit breakers and volume hold ([DELIVERABILITY.md §4.7](./DELIVERABILITY.md#47-circuit-breakers-and-the-volume-anomaly-detector)):

```json
{
  "breakers": [
    { "scope": "domain", "stream": "marketing", "domain_id": "dom_01JE…", "domain_name": "acme.com",
      "state": "open", "cause": "hard_bounce_rate", "since": "2026-12-08T09:12:00Z",
      "cooldown_until": "2026-12-08T10:12:00Z", "review_required": false, "trips": 1,
      "short_window": { "delivered": 180, "bounced": 14, "hard_bounced": 12, "complained": 0, "deferred": 3 },
      "long_window": { "delivered": 5120, "bounced": 260, "hard_bounced": 231, "complained": 2, "deferred": 41 } }
  ],
  "volume": { "scope": "volume", "stream": "all", "domain_id": null, "domain_name": null, "state": "closed", "cause": null,
              "since": null, "cooldown_until": null, "review_required": false, "trips": 0,
              "short_window": { "delivered": 0, "bounced": 0, "hard_bounced": 0, "complained": 0, "deferred": 0 },
              "long_window": { "delivered": 0, "bounced": 0, "hard_bounced": 0, "complained": 0, "deferred": 0 } },
  "hour_volume": 412, "volume_limit": 1000,
  "thresholds": { "short_window_seconds": 300, "long_window_seconds": 86400,
                  "bounce_warn_rate": 0.02, "bounce_trip_rate": 0.04,
                  "complaint_warn_rate": 0.0005, "complaint_trip_rate": 0.0008,
                  "min_attempts": 100, "min_delivered": 1000, "half_open_hourly_limit": 100 },
  "computed_at": "2026-12-08T09:30:00Z"
}
```

- `breakers` lists both streams of the organization and of every domain; a subject that never received a result is `closed` with zero counts. `state` is `closed`, `warning`, `open` or `half_open`.
- `short_window` and `long_window` are the last 5 minutes and 24 hours of delivery results. A rate is only judged on `min_attempts` final outcomes (bounces) or `min_delivered` deliveries (complaints).
- `hour_volume` is the recipients accepted this hour and `volume_limit` the anomaly limit; reaching it holds the organization for review.
- `review_required: true` means sending stays paused until support reviews it; otherwise an open breaker becomes `half_open` at `cooldown_until` and sends at most `half_open_hourly_limit` recipients an hour until it closes.

The same report is `ReputationService.GetReputation` and the MCP tool `deliverability.health` ([MCP_AND_TOOLS.md §3](./MCP_AND_TOOLS.md#3-tool-catalog)).

`cause` is `hard_bounce_rate`, `complaint_rate`, `volume_spike`, `operator` or `dmarc_failures`. A `dmarc_failures` breaker is always `warning`: DMARC reports showed Concord's own IPs failing DMARC for the domain, and sending continues until `cooldown_until` ([DELIVERABILITY.md §4.8](./DELIVERABILITY.md#48-dmarc-and-tls-rpt-reports)).

## 6b. DMARC and TLS reports

What mailbox providers report about a domain, summed per UTC day, from the DMARC aggregate and SMTP TLS reports they send to the domain's own report addresses ([DNS.md, Report addresses](./DNS.md#report-addresses)). Reports arrive about a day after the mail; a domain without reports returns empty summaries.

| Endpoint | Scope | Notes |
| :--- | :--- | :--- |
| `GET /v1/domains/{id}/dmarc` | `analytics:read` | `?days=1..400` (default 30, counted back from today in UTC); `404` for a domain of another organization |
| `GET /v1/domains/{id}/tls-reports` | `analytics:read` | same parameters |

```json
{
  "domain_id": "dom_01JE…", "domain_name": "acme.com", "days": 30, "reports": 42,
  "reporters": ["google.com", "Yahoo", "Enterprise Outlook"],
  "total": { "messages": 15200, "dkim_pass": 15010, "spf_pass": 14900, "dmarc_pass": 15050, "dmarc_fail": 150,
             "disposition_none": 15200, "disposition_quarantine": 0, "disposition_reject": 0 },
  "data": [
    { "date": "2026-12-06",
      "total": { "messages": 520, "dkim_pass": 515, "spf_pass": 510, "dmarc_pass": 515, "dmarc_fail": 5,
                 "disposition_none": 520, "disposition_quarantine": 0, "disposition_reject": 0 },
      "sources": [ { "source_ip": "203.0.113.40", "platform_ip": true, "messages": 510, "dkim_pass": 510, "spf_pass": 510,
                     "dmarc_pass": 510, "dmarc_fail": 0, "disposition_none": 510, "disposition_quarantine": 0, "disposition_reject": 0 } ] }
  ]
}
```

- `dkim_pass` and `spf_pass` count **aligned** passes as the receiver evaluated them; `dmarc_pass` is either of them. `disposition_*` is what the receiver did (`none` is the result of `p=none`, or of a pass).
- `sources` are the top 100 source IPs of the day by messages. `platform_ip: true` marks Concord's egress IPs; failures from other IPs are the domain's other senders or spoofers.
- `reporters` are up to 20 reporting organizations' names, as the reports state them.

`/tls-reports` returns `successful_sessions` and `failed_sessions` in total, and per day the counts by `policy_type` (`sts`, `tlsa`, `no-policy-found`) and `result_type` (`success`, an RFC 8460 failure such as `certificate-expired` or `sts-policy-fetch-error`, or `other`).

The same summaries are `FeedbackService.GetDMARCSummary` / `GetTLSReportSummary` and the MCP tools `deliverability.dmarc_summary` and `deliverability.tls_summary`.

## 6c. Templates

A template is MJML or HTML with [Liquid](https://shopify.github.io/liquid/) placeholders, a stable `slug` and numbered, immutable versions. A send names the slug and gives the values; the Mail Core renders the **published** version and sends the result through the same policy gates as any message. Scopes: `template:read` for the GET endpoints and preview, `template:write` for the rest (developers and marketers have both).

| Method and path | Purpose |
| :--- | :--- |
| `POST /v1/templates` | Store the next version of the template with this `slug` (creating it when new). Needs `Idempotency-Key`. `publish: true` also publishes it. `201` with `template`, `version` and `lint`. |
| `GET /v1/templates` | List templates, newest first (`limit`, `cursor`). |
| `GET /v1/templates/{id}` | A template with one version: `?version=N`, else the published one, else the newest. |
| `GET /v1/templates/{id}/versions` | Versions without bodies, newest first. |
| `POST /v1/templates/{id}/preview` | Render a stored version with `variables` (and `version`). |
| `POST /v1/templates/validate` | Compile and render a source with sample `variables` and lint it; nothing is stored. |
| `POST /v1/templates/{id}/versions/{n}/publish` | Make version `n` the one sends use (`Idempotency-Key` required). |
| `DELETE /v1/templates/{id}` | Delete the template and every version. |

```bash
curl -s https://api.concord.example/v1/templates \
  -H "Authorization: Bearer $CONCORD_KEY" -H "Idempotency-Key: tpl-receipt-1" \
  -d '{"slug":"receipt","name":"Receipt","subject":"Order {{ order_id }}",
       "html":"<p>Hi {{ name | default: \"there\" }}, your total is {{ total }}.</p>","publish":true}'

curl -s https://api.concord.example/v1/send/transactional \
  -H "Authorization: Bearer $CONCORD_KEY" -H "Idempotency-Key: order-1042" \
  -d '{"from":"billing@example.com","to":["ana@example.org"],
       "template_slug":"receipt","variables":{"order_id":"1042","total":"49.00"}}'
```

- **Source.** `subject` is required; give exactly one of `mjml` and `html`. MJML is compiled to responsive HTML when the version is stored. `text` is optional and is generated from the HTML when omitted. Each part is at most 256 KiB. At most 500 templates per organization and 1000 versions per template.
- **Variables.** A version records `required_variables`: the variables it prints or loops over, minus the ones it tests (`{% if x %}`), defaults (`| default:`) or assigns itself. A send that lacks one is refused with `422 TEMPLATE_VARIABLE_MISSING` (the problem names the variables). Values are JSON, at most 16 KiB in total. A preview shows `[name]` for a missing value and lists it in `missing_variables`.
- **Sandbox.** Liquid runs with no `include`, `render` or file access, a 2 second render timeout, a 1 MiB output cap, loops over at most 500 items nested at most twice, and a cap on filter calls. Anything outside these limits, a syntax error, or MJML that does not compile is `422 TEMPLATE_INVALID` and the detail says where. Values are HTML-escaped in the HTML part (use `| safe` only for markup you trust); `javascript:`, `vbscript:` and `data:` links and `<script>` are refused at render time; the subject is collapsed to one line.
- **Lint.** Upsert, preview and validate render the content (placeholders for missing values) and score it with the content rules of [DELIVERABILITY.md §3](./DELIVERABILITY.md#3-content-rules-policy-v2). The result has the shape of `POST /v1/messages/lint`. Findings are warnings: they never fail an upsert, and the policy still decides at send time. `lint` is `null` when the scorer is not available.
- **Publishing.** A new version is a draft. Only the published version is sent; storing a draft never changes what sends do. A send with `template_slug` must leave `subject`, `text` and `html` empty, and a marketing template cannot be used on `/v1/send/transactional`. An unknown slug, or one with nothing published, is `404 TEMPLATE_NOT_FOUND`. The replay of an idempotent send returns the original message even if the template changed or was deleted since; the idempotent request is the slug and the variables, not the rendered content.

The console edits templates with a block editor that writes MJML, or as MJML or HTML source. It opens in blocks only a source it wrote itself and saves every change as a new version.

The same operations are `TemplateService` in the Mail Core, `Client.UpsertTemplate`, `PreviewTemplate`, `PublishTemplateVersion` and the rest in `pkg/concord`, and the MCP tool `templates.validate`.

## 6d. Contacts and audiences

The contact book holds the people an organization may send marketing mail to. Scopes: `contact:read` (developer and marketer roles) and `contact:write`. Every write is audited and takes an `Idempotency-Key`. Attributes are free-form JSON, at most 16 KB per contact; `timezone` is an IANA name.

| Endpoint | Scope | Notes |
| :--- | :--- | :--- |
| `POST /v1/contacts` | `contact:write` | Creates or updates the contact with that `email`. Consent provenance is required: `consent` (`source`, `at`, optional `ip`) and `provenance`, `known` or `unknown`. `known` makes a new contact `subscribed`; `unknown` leaves it `pending` until the person confirms (double opt-in). A suppressed address never becomes subscribed, and a contact that unsubscribed or complained is not resubscribed by an upsert. `200` with the contact, `201` when it is new |
| `GET /v1/contacts` | `contact:read` | Lists contacts (`status`, `audience_id`, `limit`, `cursor`); a segment audience is evaluated on the fly |
| `GET /v1/contacts/{id}`, `DELETE /v1/contacts/{id}` | `contact:read`, `contact:write` | Reads or deletes one contact. `404` for another organization's ID |
| `POST /v1/contacts/{id}/confirmation` | `contact:write` and `send:tx` | Concord sends the double opt-in email of a `pending` contact. Body: `from` (an address on a verified domain of the organization, required) and optionally `template_slug` (a published, non-marketing template, rendered with `confirmation_url` and `confirmation_expires_at`). `Idempotency-Key` is required. It is a transactional message through the normal send path, so the send policy applies and the answer can carry its reasons (`SENDER_NOT_VERIFIED` and others). The email holds `https://<unsubscribe host>/c/<token>` (valid 7 days). At most one email per contact every 10 minutes and five per day: `429 RATE_LIMITED` with `Retry-After`. `202` with `message_id` and `expires_at`; `409` when the contact is not pending, `422 SUPPRESSED` for a suppressed address, `503 UNAVAILABLE` without `CONCORD_UNSUBSCRIBE_SECRETS` and `CONCORD_UNSUBSCRIBE_BASE_URL`. Audited as `contact.confirmation_request` |
| `POST /v1/contacts/{id}/confirmation-token` | `contact:write` | Returns a signed double opt-in token (valid 7 days) and `expires_at`, for your own confirmation email: put `https://<unsubscribe host>/c/<token>` in it. `503 UNAVAILABLE` when `CONCORD_UNSUBSCRIBE_SECRETS` is not configured |
| `POST /v1/contacts/{id}/export` | `contact:read` | The access request of a data subject: `{"contact": {...}}` with everything stored about the contact. A `POST` without side effects, because `GET /v1/contacts/{id}/export` would collide with `GET /v1/contacts/imports/{id}` |
| `POST /v1/contacts/{id}/erase` | `contact:write` | The erasure of a data subject request: deletes the contact and its audience memberships (`204`). The address stays on the suppression list when the person unsubscribed, bounced or complained; a contact in one of those states without a list entry (set through the API) gets one first, so a later import cannot mail the person again. Optional `Idempotency-Key`: a retry with it succeeds, without it a second call is `404`. Audited as `contact.erase` (no address in the audit entry) |
| `POST /v1/contacts:import` | `contact:write` | The body is the CSV file (`Content-Type: text/csv`, at most 8 MiB), `?provenance=known\|unknown`. Answers `202` with the job and a `Location` header. Header: `email`, `consent_source`, `consent_at` (RFC 3339 or `YYYY-MM-DD`), optional `consent_ip`, `timezone`; other columns become string attributes. The same key and file return the same job |
| `GET /v1/contacts/imports/{id}` | `contact:write` | Job status: `queued`, `running`, `succeeded`, `failed`, with `total_rows`, `created`, `updated`, `duplicates`, `invalid`, `suppressed`, the first row errors (`row`, `field`, `code`; never the cell value) and `failure_code`. Existing contacts keep their status; suppressed rows are counted, never subscribed |
| `POST /v1/audiences`, `GET /v1/audiences`, `GET/PATCH/DELETE /v1/audiences/{id}` | `contact:write` / `contact:read` | An audience is `static` (explicit members) or `segment`. A segment stores a `filter`: `{"and":[...]}`, `{"or":[...]}`, `{"not":{...}}` or `{"field","op","value"}` (`in` takes an array). At most depth 5, 50 conditions and 8 KiB |
| `POST /v1/audiences/{id}/members`, `POST /v1/audiences/{id}/members/remove` | `contact:write` | `{"contact_ids":[...]}` for a static audience |
| `POST /v1/audiences/preview` | `contact:read` | `{"audience_id"}` or `{"filter"}`: the number of matching contacts and a sample |

The confirmation email is sent on the transactional stream: it answers the person's own sign-up request, carries one link and no promotion, and must reach the inbox even when the marketing stream is paused or throttled ([DELIVERABILITY.md](./DELIVERABILITY.md), [COMPLIANCE.md](./COMPLIANCE.md)). Importing contacts of `unknown` provenance does not send confirmations on its own: call `RequestConfirmation` for each pending contact you want to reach.

Statuses move `pending` to `subscribed`, `unsubscribed`, `bounced` or `complained`; `complained` is final. An unsubscribe (link, one-click or API), a hard bounce and a complaint move the matching contact. Reasons: `INVALID_ARGUMENT` (bad consent, attributes, timezone, filter or CSV header), `NOT_FOUND`, `ALREADY_EXISTS`, `SUPPRESSED` (`409`), `MESSAGE_TOO_LARGE`. The Go SDK has `UpsertContact`, `ImportContacts`, `WaitForImport`, `RequestConfirmation`, `ExportContact` and `EraseContact`; the tools are `contacts.upsert`, `contacts.get`, `contacts.list` and `audiences.list` ([MCP_AND_TOOLS.md](./MCP_AND_TOOLS.md)).

## 6e. Campaigns

A campaign sends one marketing message, rendered from a published marketing template, to every contact of an audience. Scopes: `campaign:read` (get, list), `campaign:write` (create, update, and with `send:mkt` schedule, pause, resume and cancel) and `campaign:draft` (create and update only: the scope of agent keys, which can prepare a campaign and never send it). The developer, marketer, owner and admin roles hold `campaign:read` and `campaign:write`. Creates take an `Idempotency-Key`.

| Endpoint | Scope | Notes |
| :--- | :--- | :--- |
| `POST /v1/campaigns` | `campaign:write` or `campaign:draft` | Creates a `draft`: `name`, `domain_id`, `audience_id`, `template_slug` (a published marketing template, or `all`-stream), `from` (an address on the domain) and optional `variables` (one object for every recipient, at most 16 KiB; a contact's own attributes win). `201`. The domain, audience and template must be the organization's own, otherwise `404` |
| `GET /v1/campaigns`, `GET /v1/campaigns/{id}` | `campaign:read` | Lists (newest first, `limit`, `cursor`) or reads campaigns with `status`, `failure_reason` and `counts` (`total`, `sent`, `suppressed`, `skipped`) |
| `PATCH /v1/campaigns/{id}` | `campaign:write` or `campaign:draft` | Changes a draft; absent fields keep their value, `variables` replaces the object. Any other status is `409 CAMPAIGN_STATE_CONFLICT` |
| `POST /v1/campaigns/{id}/schedule` | `campaign:write` and `send:mkt` | Sends the draft at `send_at` (RFC 3339; absent means now; at most five minutes in the past and one year ahead). The template must still be published and the domain verified: otherwise `TEMPLATE_NOT_FOUND`, `TEMPLATE_INVALID` or `DOMAIN_NOT_VERIFIED`. `scheduled` |
| `POST /v1/campaigns/{id}/pause`, `/resume`, `/cancel` | `campaign:write` and `send:mkt` | Pause stops before the next batch (a paused campaign keeps its position). Resume continues from it. Cancel is final and recalls nothing already accepted. Repeating the same call succeeds; a finished campaign is `409 CAMPAIGN_STATE_CONFLICT` |

**Statuses.** `draft`, `scheduled` (waiting for its send time), `fanning_out`, `paused` (by a person, or by the campaign itself, see `failure_reason`), `completed`, `canceled` and `failed`.

**How it sends.** The send time is a one-off schedule of the core ([§3a](#3a-scheduled-sends)), so the same fencing token (`lease_epoch`) guarantees one replica works on it at a time. The core reads the audience newest first in batches of 100 and sends one message per contact on the marketing stream through the normal send path, so every policy gate applies to every message: the contact must be `subscribed` with consent (a `pending` contact is counted `skipped`, an unsubscribed, bounced or complained one `suppressed`), the sender domain verified and aligned, and the platform adds the per-recipient RFC 8058 `List-Unsubscribe` headers ([DELIVERABILITY.md §4.6](./DELIVERABILITY.md#46-one-click-unsubscribe-rfc-8058)). A segment audience is evaluated while the campaign runs. The position in the audience and the counters are stored in one transaction per batch and each message's idempotency key is `cmp-<campaign>-<contact>`, so a crash, a pause or a replaced scheduler resumes where it stopped and never sends a contact twice. If the send path answers `QUOTA_EXCEEDED`, `RATE_LIMITED` or `SENDING_PAUSED` the campaign pauses itself with that `failure_reason`; five campaign-wide refusals in a row (template, domain, content, compliance) or a deleted audience (`NOT_FOUND`) fail it. Messages carry the tags `campaign` and `campaign-<id>`.

The same operations are `CampaignService` in the Mail Core, `Client.CreateCampaign`, `UpdateCampaign`, `ScheduleCampaign` and the rest in `pkg/concord`, and the tools `campaigns.create_draft`, `campaigns.get` and `campaigns.list` ([MCP_AND_TOOLS.md](./MCP_AND_TOOLS.md)); no tool schedules a campaign. Operations: [runbooks/campaigns.md](./runbooks/campaigns.md).

## 6f. Settings

The decision is [ADR-032](./adr/ADR-032-settings-catalog-defaults-and-layered-overrides.md). The catalog is built (registry, layered resolution, REST, SDK, `concordctl`, tools). Registered today: `sending.daily_quota` and `sending.mcp_hourly_budget`, which the policy gates read (the plan limit and the organization's own choice, capped by the plan), the plan-scope entries `mailboxes.max_count` (enforced when a mailbox is created) and `mailboxes.storage_bytes` (the default quota of a new mailbox), `retention.max_body_days`, which is shown but no gate enforces yet, and the [access rules](#organization-access-rules) `security.mfa_required`, `security.sso_required` and `security.ip_allowlist`. New organizations, domains, plan changes and mailboxes get their defaults from the catalog automatically ([ADR-032](./adr/ADR-032-settings-catalog-defaults-and-layered-overrides.md)). Not built: the domain scope and the console. Plan limits are also read through `UsageService.GetPlanLimits` ([§6](#6-usage)).

A setting has a dotted `key` (for example `sending.daily_quota`), a `category`, a `type`, an allowed `range`, and an effective `value` with its `source`: `default`, `plan`, `organization` or `override`. `source` is an extensible enum ([§2](#2-conventions)).

| Endpoint | Scope | Notes |
| :--- | :--- | :--- |
| `GET /v1/settings` | `settings:read` | The effective values the organization may see, grouped by category, each with `source`, `range` and `editable` (whether the caller may change it). `?category=` filters |
| `GET /v1/settings/{key}` | `settings:read` | One setting. An unknown key, or one the organization may not see, is `404 NOT_FOUND` |
| `PATCH /v1/settings/{key}` | `settings:write` | Sets the organization's own value: `{"value": 120}`. Needs the `settings:write` scope (the organization `owner` and `admin` roles hold it; `developer` reads), and the value must be within the plan's range. `{"value": null}` returns to the plan's or the default value |

Problem reasons: `SETTING_OUT_OF_RANGE` (422, the value is outside the plan's allowed range; the problem details carry the range), `SETTING_NOT_EDITABLE` (403, the catalog does not let organizations change this key, or a staff override is in force; the details carry the source) and `INVALID_ARGUMENT` (400, wrong type). A change is audited.

**Staff overrides** are not on the REST API. They are `AdminService` RPCs, called only by the staff console ([ADR-026](./adr/ADR-026-platform-admin-plane-and-abuse-desk.md)):

- `SetSettingOverride(org_id, key, value, reason, ticket, expire_time, staff_id)`: `reason` and `ticket` are required, `expire_time` is optional (at most a year ahead; an expired override is ignored). An override may exceed the plan's range but never removes a hard rule. It is audited with `actor_type = staff` and the organization sees it in its audit log.
- `ClearSettingOverride(org_id, key, reason, ticket, staff_id)`: removes it; the value falls back to the next layer.
- `GetOrganizationSettings(org_id, key?, staff_id)` shows every layer of an organization's settings, and `SetPlatformSetting(key, value, staff_id)` sets or removes the platform value that replaces the built-in default. While an override is in force, `PATCH /v1/settings/{key}` is `SETTING_NOT_EDITABLE`.

The same operations are `SettingsService` in the Mail Core (`ListSettings`, `GetSetting`, `UpdateSetting`, `ResetSetting`), SDK methods in `pkg/concord` (`ListSettings`, `Settings`, `GetSetting`, `UpdateSetting`, `ResetSetting`) and three tools ([MCP_AND_TOOLS.md](./MCP_AND_TOOLS.md#settings-and-credits-tools)): `settings.list` and `settings.get` (risk `read`, scope `settings:read`) and `settings.update` (risk `write`, scope `settings:write`; it sends no mail and every call needs the user's confirmation). **Command line.** `concordctl settings list|get|set|reset` is the organization's command line for the same operations (`set` is `PATCH`, `reset` is `{"value": null}`); it reads `CONCORD_API_KEY` and `CONCORD_API_URL`. Staff use the `concordctl admin` group, which calls `AdminService` as the operator workload: `concordctl admin settings show|override|clear-override|platform-set` (`override` takes `--staff`, `--reason`, `--ticket` and `--expires`). A test, `TestEverySettingsRPCHasACommandAndAToolOrAReason`, fails when a setting or a settings RPC has no command or tool and no written exemption ([ADR-032](./adr/ADR-032-settings-catalog-defaults-and-layered-overrides.md) point 6). The staff RPCs are tools of the separate staff MCP server ([MCP_AND_TOOLS.md](./MCP_AND_TOOLS.md#staff-tools-as-built)) and routes of the staff console API ([§6i](#6i-staff-console-api)).

**Payment methods.** The setting `billing.payment_methods` lists the payment methods the organization may use (`card`, `sepa_debit`, `us_bank_account`, `bank_transfer`, `paypal`, `invoice`; an extensible enum). Organizations read it with `GET /v1/settings/billing.payment_methods` and cannot change it; staff set the platform and plan values and per-organization overrides ([ADR-027 payment methods addendum](./adr/ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-payment-methods)). Saved methods themselves are managed on the Stripe Customer Portal, never through this API.

Plan and usage information stays on the usage endpoints ([§6](#6-usage)); this section does not repeat it.

## 6g. Billing

Organizations pay on pages Stripe hosts; Concord never sees card data ([ADR-027](./adr/ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-stripe-is-the-billing-provider)). Both endpoints need the `billing:write` scope (owner and admin roles; not grantable to an OAuth client) and return a single-use URL to open in a browser. The plan changes only after Stripe reports the payment, never on the response.

| Endpoint | Scope | Notes |
| :--- | :--- | :--- |
| `POST /v1/billing/checkout` | `billing:write` | `{"plan":"growth","interval":"monthly"}` (`interval` is `monthly` or `yearly`, default `monthly`). Returns `{"url":"https://checkout.stripe.com/…"}`. The payment methods are those of `billing.payment_methods` |
| `POST /v1/billing/portal` | `billing:write` | Returns the Customer Portal `url` where the organization changes its payment methods, reads invoices and cancels |

Problem reasons: `BILLING_NOT_ENABLED` (422), `PLAN_NOT_PURCHASABLE` (422), `BILLING_BY_INVOICE` (409). The SDK has `CreateCheckout` and `CreatePortal`, the CLI `concordctl billing checkout|portal`. There is no MCP tool: a payment page is for a person.

A payment that fails starts a grace period of `billing.payment_grace_days` (default 7), after which the organization moves to the `restricted` plan until a payment succeeds ([OPERATIONS.md](./OPERATIONS.md#syncing-stripe-payment-methods)). Nothing is deleted.

Stripe calls `POST /webhooks/stripe` on the unsubscribe host (the edge role, no API key; the signature is the authentication). The raw body is limited to 256 KiB. `400` means the signature did not verify, `404` the billing driver takes no webhooks, `503` (with `Retry-After`) that Stripe should retry; any other answer is `200` and an already-seen event ID is acknowledged without being applied again.

## 6i. Staff console API

`concord-api --role=admin` serves the staff console's backend ([ADR-026](./adr/ADR-026-platform-admin-plane-and-abuse-desk.md)) on its own origin and port, behind the Zero Trust connector. It is not part of `/v1/openapi.json` and is not an integration API. It is the only HTTP caller of `AdminService` and holds `CONCORD_ADMIN_TOKEN`; the Mail Core still validates and audits every call.

**Gates, in order; each fails closed.**

1. **Identity.** The connector sets a subject header (`X-Concord-Staff-Subject`) and an ingress secret header (`X-Concord-Ingress-Token`, compared in constant time). A request without the secret is `401 UNAUTHENTICATED`; a subject that is not on the staff roster is `403`. The roster (`CONCORD_ADMIN_ROSTER_FILE`) maps each subject to a staff ID (never an email address) and a role (`support`, `abuse`, `sre`, `admin`) until the core has a `platform_staff` table.
2. **Session.** `POST /admin/v1/session` (identity only) sets the `concord_staff_session` cookie (`HttpOnly`, `Secure`, `SameSite=Strict`, HMAC-signed, `CONCORD_ADMIN_SESSION_TTL`, default 2 h) and returns the staff ID, role, permissions, the visible menus and the CSRF token. Every other route needs the cookie and it must belong to the same identity. `GET /admin/v1/session` returns the same view; `DELETE` clears the cookie.
3. **CSRF.** Every unsafe request needs `Origin` equal to `CONCORD_ADMIN_ORIGIN` and the session's token in `X-Concord-CSRF`.
4. **Role.** Each route needs one permission; a role without it gets `403 UNAUTHORIZED_SCOPE` before the core is called.

Every write needs `reason` (1 to 200 characters of letters, digits, spaces and `. , ; : ! ? ( ) / _ # + - '`) and `ticket`; both are validated before the call and sent to the core where its RPC has the fields. `SuspendOrganization`, `ResumeOrganization`, `RestoreOrganization` and `SetOrganizationPlan` have no reason or ticket field, so for them the ticket is only in the service's log line. Bodies are JSON, at most 64 KiB, with no unknown fields. Errors are problem documents like the REST API.

| Route | Permission (roles) | RPC |
| :--- | :--- | :--- |
| `GET /admin/v1/organizations/{org}/settings?key=` | `admin:read` (all) | `GetOrganizationSettings` |
| `PUT /admin/v1/organizations/{org}/settings/{key}/override` | `admin:settings.write` (admin) | `SetSettingOverride`: `value`, `reason`, `ticket`, `expires_at?` |
| `POST /admin/v1/organizations/{org}/settings/{key}/override/clear` | `admin:settings.write` (admin) | `ClearSettingOverride` |
| `PUT /admin/v1/platform/settings/{key}` | `admin:platform_settings.write` (admin) | `SetPlatformSetting`: `value` (null removes) |
| `POST /admin/v1/organizations/{org}/suspend` | `admin:org.suspend` (abuse, admin) | `SuspendOrganization`: `code` |
| `POST /admin/v1/organizations/{org}/resume`, `/restore` | `admin:org.lifecycle` (admin) | `ResumeOrganization`, `RestoreOrganization` |
| `POST /admin/v1/organizations/{org}/plan` | `admin:org.plan` (admin) | `SetOrganizationPlan`: `plan` |
| `GET /admin/v1/organizations/{org}/credits` | `admin:read` (all) | `ListOrganizationCreditLedger` |
| `POST /admin/v1/organizations/{org}/credits/grants` | `admin:credits.write` (admin) | `GrantCredit`: `amount`, `idempotency_key`, `expires_at?` |
| `POST /admin/v1/organizations/{org}/credits/{entry}/reverse` | `admin:credits.write` (admin) | `ReverseCreditEntry`: `idempotency_key` |
| `GET /admin/v1/domain-disputes`, `/{dispute}` | `admin:disputes.read` (abuse, admin) | `ListDomainDisputes`, `GetDomainDispute` |
| `POST /admin/v1/domain-disputes/{dispute}/resolve` | `admin:disputes.resolve` (abuse, admin) | `ResolveDomainDispute`: `decision` |
| `POST /admin/v1/billing/payment-methods/sync` | `admin:billing.sync` (admin) | `SyncBillingPaymentMethods`: `dry_run` |

Metrics: `concord_staff_requests_total{operation,result}` and `concord_staff_request_duration_seconds{operation}`; no staff, organization or ticket labels. The access log line carries the staff ID, operation, result and request ID. Menus with no RPC behind them are reported in the session view with `backing: none` or `partial`.

## 6h. Credits

**Built (2026-12-16), except `usage` entries and the Stripe customer balance, which are not built yet (`plans.yaml` has prices since 2026-12-16).** The decision is the credits addendum of [ADR-027](./adr/ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-credits-and-gift-credits). The organization can read its credits and can never write them.

| Endpoint | Scope | Notes |
| :--- | :--- | :--- |
| `GET /v1/credits` | `credits:read` | The balance and the soonest expiry: `{"balance": 2500, "currency": "usd", "next_expiry_at": "…", "next_expiry_amount": 500}`. Amounts are integers in the smallest unit of the currency (cents) |
| `GET /v1/credits/ledger` | `credits:read` | The read-only history, newest first (`limit`, `cursor`). Each entry has `id`, `kind` (`gift`, `purchase`, `usage`, `expiry` or `reversal`), `amount`, `balance_after`, `actor_type` (`staff`, `system` or `stripe`), `reason`, `reverses` and `created_at`. |

There is no `POST`, `PATCH` or `DELETE` on credits. The one write that touches them is a purchase: `POST /v1/billing/credits/checkout` (scope `billing:write`, body `{"amount": 5000}`, within the catalog settings `billing.credit_purchase_min` and `billing.credit_purchase_max`) returns a Stripe Checkout URL that uses the organization's `billing.payment_methods`. The `purchase` entry is written only on `payment_intent.succeeded` (idempotent on the payment intent), never while pending. A full refund or a dispute writes a `reversal` entry; a payment in another currency than the ledger's is refused (`currency_mismatch` metric) and handled by staff. Staff `AdminService` also has `ListOrganizationCreditLedger`. The `kind` and `actor_type` response enums are `x-extensible-enum`.

**Staff.** `AdminService` has `GrantCredit(organization_id, amount, reason, ticket, expires_at, idempotency_key)` and `ReverseCreditEntry(organization_id, entry_id, reason, ticket, idempotency_key)`. Only the staff `admin` role can call them. A repeated idempotency key returns the first entry. Problem reasons: `CREDIT_GRANT_TOO_LARGE` (422, the amount is above `billing.max_gift_credit_per_grant`) and `CREDIT_ENTRY_NOT_REVERSIBLE` (409, the entry is itself a reversal or was reversed already).

SDK methods: `GetCredits` and `ListCreditLedger`. MCP tool: `credits.get` (risk `read`, scope `credits:read`); no tool writes credits. Command line: `concordctl credits balance|ledger` for the organization, and for staff `concordctl admin credits grant <org_id> --amount … --reason … --ticket … [--expires …]`, `concordctl admin credits reverse <org_id> <entry_id> --reason … --ticket …` and `concordctl admin credits ledger <org_id>`. `grant` and `reverse` require `--reason` and `--ticket`, and the core refuses them to any staff role but `admin`.

## 7. Sandbox

Requests with a `concord_test_` key run the full pipeline (validation, rendering, policy, scanning, webhooks) but never leave the platform. The content gates apply to sandbox mail exactly as to live mail, so a sandbox send predicts a live one: content refused with a test key would be refused with a live key. Magic recipients produce deterministic outcomes:

| Recipient | Result |
| :--- | :--- |
| `delivered@sandbox.concord.dev` | `email.delivered` |
| `bounce@sandbox.concord.dev` | `email.bounced` (hard) and a sandbox suppression entry |
| `defer@sandbox.concord.dev` | `email.deferred`, then delivered |
| `complaint@sandbox.concord.dev` | `email.delivered`, then `email.complained` |

Sandbox data is isolated from live data and purged after 7 days.

## 8. Privacy and account endpoints

`DELETE /v1/privacy/erase`, `GET /v1/privacy/export`, `GET /v1/audit-logs`, and `DELETE /v1/orgs/{orgId}` are described in [COMPLIANCE.md §2](./COMPLIANCE.md#2-data-subject-rights). They require the `owner` or `admin` role. `GET /v1/usage` (§6) needs the `usage:read` scope, which API keys can carry and every console role except `mailbox_user` grants.

## 9. Console endpoints

`concord-api` serves the web console's JSON endpoints under `/console/v1` when `CONCORD_CONSOLE_TOKEN` and `CONCORD_CONSOLE_ORIGIN` are set. They are a backend for the console, not a public integration surface: use API keys for automation. The adapter keeps no identity state; every call goes to the Mail Core's `IdentityService` with the console's service token.

### Session and browser protections

- Signing in sets `__Host-concord_session`: an opaque token, `HttpOnly`, `Secure`, `SameSite=Lax`, `Path=/`, no `Domain`. The core stores only its SHA-256. A session ends after 12 h without use or 7 days in all, and on logout.
- Every unsafe request (`POST`, `PUT`, `PATCH`, `DELETE`) must carry an `Origin` equal to the console origin or, when the browser sends none, `Sec-Fetch-Site: same-origin`. Requests with a session also need `X-CSRF-Token`, which the console reads from `GET /console/v1/session` or the sign-in response. No CORS headers are sent, and responses are `Cache-Control: no-store`.
- Login always issues a new session and ends one presented with the request. Changing the password, turning TOTP on or off, and completing a password reset end every session of the user; the first three return a new cookie. Confirming the address for the first time also ends every session, so sign in again afterwards.
- Signing up again for an address whose account is not yet confirmed keeps neither password: the account gets a random password nobody knows, its sessions end and any second factor is cleared, and the address is e-mailed a link to choose a password (`/reset-password`, which also confirms the address). Only the mailbox owner can then set a password. TOTP can only be turned on once the address is confirmed.
- Sign-up, resend-verification and password-reset requests answer `202` whether or not the address has an account, and take the same time: the token and the e-mail are made after the answer. Every failed login is the same `401 UNAUTHENTICATED`. Attempts are limited per client address and per account (failures included) with `429 RATE_LIMITED` and `Retry-After`; using an e-mailed or second-step token is also limited per client address. The client address is the one the trusted ingress reports (`CONCORD_TRUSTED_PROXIES`), never an `X-Forwarded-For` the client wrote.
- Invitation e-mails come from the platform and contain no text the inviting organization controls (not even its name); the invitee sees the organization after signing in. Invitations are limited per organization and per inviting user (50 a day each).

### Endpoints

| Method and path | Purpose |
| :--- | :--- |
| `POST /console/v1/signup` | Create an account (`email`, `password` of 12 to 128 characters); a verification link is e-mailed |
| `POST /console/v1/verify-email`, `POST /console/v1/verify-email/resend` | Confirm the address with the e-mailed token; send a new link |
| `POST /console/v1/login`, `POST /console/v1/login/mfa` | Password step; with TOTP or a passkey on it returns `mfa_token` (5 minutes, single use) with `totp_available` and `passkey_available`, for the second step with a `code` or a `recovery_code` (TOTP) or a passkey (`login/passkey/*` below) |
| `POST /console/v1/login/passkey/begin`, `POST /console/v1/login/passkey/finish` | Passkey sign-in. Begin takes an optional `mfa_token` and returns `challenge_token` and `options`; finish takes `challenge_token`, the same `mfa_token` and the browser's `credential`, and sets the session cookie. See [Passkeys](#passkeys-webauthn) |
| `POST /console/v1/logout` | End this session |
| `GET /console/v1/session` | User, session, memberships and `csrf_token`. A membership the session cannot use now carries `access_restriction` (`MFA_REQUIRED`, `SSO_REQUIRED` or `IP_NOT_ALLOWED`) |
| `GET /console/v1/sessions`, `DELETE /console/v1/sessions/{id}` | List and end this user's sessions |
| `POST /console/v1/password` | Change the password (current password required) |
| `POST /console/v1/password-reset`, `POST /console/v1/password-reset/complete` | E-mail a reset link (30 minutes, single use); set a new password with it |
| `POST /console/v1/totp/enroll`, `/totp/confirm`, `/totp/disable` | TOTP (RFC 6238, 6 digits, 30 s): enrolling needs the password, confirming returns 10 recovery codes once, disabling needs the password and a code |
| `GET /console/v1/passkeys`, `POST /console/v1/passkeys/register/begin`, `POST /console/v1/passkeys/register/finish`, `POST /console/v1/passkeys/{id}/remove` | Passkeys: list, add (password required) and remove (password required); adding or removing ends every session and returns a new cookie. The first passkey of a user with no second factor also returns 10 single-use `recovery_codes` once (a user who already has TOTP keeps theirs); a recovery code signs in at the second step of a password login for any user with a second factor, so a lost passkey is not a lockout |
| `POST /console/v1/orgs`, `GET /console/v1/memberships` | Create an organization (you become its owner; a confirmed address is required); list yours |
| `GET /console/v1/orgs/{org}/members`, `PATCH` and `DELETE /console/v1/orgs/{org}/members/{user}` | List members (`member:read`), change a role or remove a member (`member:write`; anyone may leave) |
| `POST`, `GET /console/v1/orgs/{org}/invitations`, `DELETE /console/v1/orgs/{org}/invitations/{id}` | Invite an address with a role (the token is only e-mailed, valid 7 days), list and withdraw invitations |
| `GET`, `PATCH`, `DELETE /console/v1/orgs/{org}` | Read the organization (`member:read`), change its name and `tx_body_purge_days` (`org:write`), delete it (owner only, `?confirm=<slug>` required). Delete answers `202` with `purge_at`: the organization is locked at once and its data is purged after 30 days ([COMPLIANCE.md §3](./COMPLIANCE.md#3-data-retention-schedule)) |
| `POST /console/v1/invitations/accept` | Join with an invitation addressed to your confirmed address |
| `GET`, `PUT`, `DELETE /console/v1/orgs/{org}/sso` | The organization's OpenID Connect provider ([below](#single-sign-on-openid-connect)); owner only |
| `POST /console/v1/sso/start`, `GET /console/v1/sso/callback` | Single sign-on: `start` takes `email` and returns `authorization_url`; the provider sends the browser to `callback` |
| `GET /console/v1/oauth/grants`, `DELETE /console/v1/oauth/grants/{id}` | The MCP clients you authorized (client name, organization, scopes, resource, last use) and revoking one with all its tokens; served with `CONCORD_OAUTH_ENABLED` |

With `CONCORD_OAUTH_ENABLED`, the console origin also serves the OAuth 2.1 authorization server of the MCP server (`/.well-known/oauth-authorization-server`, `/oauth/register`, `/oauth/authorize`, `/oauth/token`, `/oauth/revoke`). Those endpoints follow the OAuth RFCs (form-encoded requests, RFC 6749 JSON errors, CORS for clients) instead of the REST conventions, so they are documented in [MCP_AND_TOOLS.md §6](./MCP_AND_TOOLS.md#6-oauth-21-authorization-as-built) and not in the OpenAPI document.

### Roles

| Role | Permissions |
| :--- | :--- |
| `owner` | Everything, including managing owners. An organization always keeps at least one owner |
| `admin` | Everything except managing owners |
| `developer` | Transactional sending, templates, DNS, credentials, webhooks, suppressions, analytics, inbound mail (mailboxes, aliases, routes), read usage and members |
| `marketer` | Marketing sending, templates, campaign drafts, suppressions, analytics, read DNS, usage and members |
| `mailbox_user` | Mailbox search, read and drafts |

Permissions are the same scopes API keys carry (`model.Role.Scopes`), so a console member and a key are checked by one rule. A member may assign or change only roles their own role can manage. An organization the caller does not belong to answers `404`; a missing permission answers `403`.

### Passkeys (WebAuthn)

Passkeys are public-key credentials the user keeps in a platform authenticator, a security key or a password manager. They are for the console and webmail only; mail clients use [app passwords](./INBOX.md).

- **Relying party.** The relying party ID is the host name of `CONCORD_CONSOLE_URL` and the only accepted origin is its origin, so `CONCORD_CONSOLE_URL` must be the URL the console is served from (the same origin as `CONCORD_CONSOLE_ORIGIN`). A passkey registered for one host does not work on another. The URL needs a DNS host name; an IP address cannot be a relying party ID and the core refuses to start with one.
- **Policy.** User verification (PIN or biometrics) is always required and credentials are discoverable, so one passkey is two factors and a passkey sign-in needs no second step. Its session counts as multi-factor (`session.mfa` is true), the same as one that went through a TOTP code. No attestation is requested: the platform does not restrict which authenticators a user may own. A user has at most 10 passkeys.
- **MFA.** A user with a passkey, TOTP or both must pass a second step after the password: login answers `mfa_required` with `totp_available` and `passkey_available`. A passkey answers it through `login/passkey/begin` with the `mfa_token` (only the user's own passkeys are offered) and `login/passkey/finish` with the same `mfa_token`, which is then spent. Without a password step, `login/passkey/begin` with no `mfa_token` is a usernameless sign-in: the authenticator offers the passkeys it holds for this site.
- **Ceremonies.** `begin` returns `challenge_token` (`cpkc_...`, opaque) and `options`, a JSON object `{"publicKey": {...}}`: pass `options.publicKey` to `PublicKeyCredential.parseCreationOptionsFromJSON` (registration) or `parseRequestOptionsFromJSON` (sign-in), call `navigator.credentials.create()` or `get()`, and send the result's `toJSON()` as `credential` to `finish`. A challenge lives 5 minutes and answers once, also when the answer is refused; it can only be finished by the user it was issued to. A refused registration is `400 INVALID_ARGUMENT`; every failed sign-in is the same `401 UNAUTHENTICATED`.
- **Adding and removing.** Both need the password, need a confirmed address (adding), end every session of the user and return a new cookie, like turning TOTP on or off. The list never shows key material.
- **Cloned authenticators.** Every successful sign-in advances the credential's signature counter. A counter that does not advance (authenticators that always report 0 are exempt) means the credential was probably copied: the sign-in is refused, the passkey is flagged (`clone_suspected_at`) and no longer signs anyone in, and the user is expected to remove it and register again. Each event is in the identity audit trail.
- **Audit.** The identity trail records `identity.passkey_add`, `identity.passkey_remove`, `identity.passkey_use` (also its failures, with the reason) and `identity.passkey_clone_suspected`. It never holds a credential, key or address.

### Single sign-on (OpenID Connect)

An organization signs its members in with its own identity provider. SAML is not supported.

- **Setup (owner, signed in with a password or passkey).** Register `<console URL>/console/v1/sso/callback` as redirect URI at the provider (`GET .../sso` returns it), then `PUT /console/v1/orgs/{org}/sso` with `issuer`, `client_id`, `client_secret` (write-only; empty keeps the stored one for the same issuer and client), `email_domain`, `default_role` (not `owner`), `enabled` and `trust_idp_mfa`. The domain must be a verified domain of the organization (`422 DOMAIN_NOT_VERIFIED`), and stays required: without it sign-in stops.
- **Flow.** Authorization code with PKCE (S256), `state` bound to the browser by the `__Host-concord_sso` cookie, and `nonce`. The provider must serve discovery at the issuer over HTTPS on a public address, sign ID tokens with RS256, RS384, RS512, ES256 or ES384, and send `email` (with `email_verified` not false) in the configured domain. A failed sign-in returns to `/login/?sso_error=<reason>`.
- **Membership.** The first sign-in creates the account if needed (without a password) and adds the member with `default_role`; a member keeps their role. Removing someone from the provider stops new sign-ins; also remove the member to end their access now.
- **The session** is the same cookie and lifetime as a password session, but reaches that organization alone and cannot manage the account (password, second factors, sessions, new organizations, invitations). It counts as multi-factor when the ID token's `amr` contains `mfa`, or `trust_idp_mfa` is set. Turning the provider off or removing it ends its sessions.

## 10. Public edge endpoints

`concord-api --role=edge` serves the platform's public, unauthenticated endpoints as a separate deployment (`edge` in the concord-api chart). It shares no handler, port or credential with the REST API: it holds only `CONCORD_EDGE_TOKEN`, which opens the Mail Core's `EdgeService` and nothing else, and every decision is made by the core. These endpoints are not in `/v1/openapi.json`, because they are not part of the integration API: mailbox providers and recipients call them, never customers.

| Host | Method and path | Behavior |
| :--- | :--- | :--- |
| Host of `CONCORD_UNSUBSCRIBE_BASE_URL` | `POST /u/{token}` | RFC 8058 one-click unsubscribe. The body must be `List-Unsubscribe=One-Click` (`application/x-www-form-urlencoded` or `multipart/form-data`), otherwise `400`. Suppresses the recipient for the token's stream and answers `200` with a short HTML page; a repeat answers the same and changes nothing |
| Host of `CONCORD_UNSUBSCRIBE_BASE_URL` | `GET /u/{token}` | A confirmation page whose button posts the one-click form. It never unsubscribes: link scanners and previews follow GET links |
| Host of `CONCORD_UNSUBSCRIBE_BASE_URL` | `GET /c/{token}` | A confirmation page whose button posts the double opt-in. It never confirms: link scanners follow GET links |
| Host of `CONCORD_UNSUBSCRIBE_BASE_URL` | `POST /c/{token}` | Confirms the contact (`pending` to `subscribed`, with the confirmation time). A repeat answers the same; a forged, expired or foreign token, or a suppressed address, gets a `409` page |
| `links.<domain>` | `GET /c/{token}` | Click tracking, only for a domain that turned tracking on. `302` to the destination sealed inside the token, `Cache-Control: no-store`, `Referrer-Policy: no-referrer`. A malformed, forged, expired or foreign token, or a host that is not `links.` plus the message's domain, gets the uniform `404` and never a redirect. `HEAD` answers `200` and records nothing |
| `links.<domain>` | `GET /o/{token}` | Open tracking pixel: always a `200` with a 43-byte transparent GIF and `Cache-Control: no-store, no-cache, max-age=0`, even for a token that is not valid (so a broken token reveals nothing) |
| `mta-sts.<domain>` | `GET /.well-known/mta-sts.txt` | The domain's MTA-STS policy (`text/plain`, `Cache-Control: public, max-age=300` at most), [DNS.md](./DNS.md#mta-sts-as-built) |
| `autoconfig.<domain>` | `GET /.well-known/autoconfig/mail/config-v1.1.xml`, `GET /mail/config-v1.1.xml` | Thunderbird autoconfig of a domain with inbound mail (`application/xml`), [DNS.md](./DNS.md#mail-client-autoconfig-as-built) |
| `autodiscover.<domain>` | `POST /autodiscover/autodiscover.xml`, `GET /autodiscover/autodiscover.json/v1.0/{email}` | Outlook autodiscover (POX document, or the v2 JSON redirect to it); a body that is not an `Autodiscover` request with an `EMailAddress` is `400` |

- **Uniform 404.** An unknown host, path or method, a malformed or forged token, a token of a deleted message, and an unknown or unverified domain all get the same `404` with the same `text/plain` body. Malformed tokens and hosts are refused before the core is called.
- **Errors.** Plain text, not problem+json (the callers are mail clients and browsers): `400` for a wrong one-click body, `413`-sized bodies (over 4 KiB) are refused as `400`, `429` with `Retry-After` when rate limited, `503` with `Retry-After: 5` when the core is unreachable or the edge token is wrong (never a `404`, so a misconfiguration cannot be probed or mistaken for an unknown token).
- **Tracking.** The `links.<domain>` routes have their own per-address limit (50 requests per second, burst 500, counted apart from the one below), because a newsletter sent in one go is opened in a burst. They never log or store the client's address or User-Agent: the edge passes the User-Agent to the core, which keeps only its coarse class. A recipient who is suppressed or unsubscribed still follows the link, but no event is recorded.
- **Rate limit.** Per client address, 2 requests per second with a burst of 20, with `RateLimit-*` headers. The client address is the one the trusted ingress reports (`CONCORD_TRUSTED_PROXIES`, required in production). Every edge replica counts in Valkey, so the limit is per client, not per replica (20 requests per 10-second window there); if Valkey fails, each replica falls back to its own in-memory token bucket.
- **Headers.** Every response carries `Strict-Transport-Security`, `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, `Cross-Origin-Resource-Policy` and `Cross-Origin-Opener-Policy: same-origin` and `X-Request-Id`. Pages have a `default-src 'none'` CSP that allows only their own inline style (by hash) and `form-action 'self'`, and `Cache-Control: no-store`. No cookies, no scripts.
- **Privacy.** Tokens are never logged (the access log records the route pattern, not the path), and the pages show no address.
