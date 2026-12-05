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
| `concord_test_` | Sandbox key ([§6](#6-sandbox)) | No |
| `concord_smtp_` | SMTP submission only ([SMTP.md](./SMTP.md)) | Yes |
| `concord_mcp_` | MCP and tool calling only | Yes, within its budget |

- A key belongs to one organization and carries scopes (`send:tx`, `send:mkt`, `mail:read`, `dns:read`, …), an optional domain binding, and an optional `allowed_from` address.
- The secret is shown once at creation. Rotate by creating a second key, deploying it, and revoking the first; revocation takes effect in under a second.
- The console uses a session cookie, not API keys.

## 2. Conventions

| Topic | Rule |
| :--- | :--- |
| Format | JSON, UTF-8. Timestamps are RFC 3339 UTC. IDs are prefixed strings (`msg_…`, `dom_…`) |
| Idempotency | `Idempotency-Key` header on every `POST` that creates or sends. The same key with the same body returns the original response for 24 h after the first request completed; with a different body it returns `409`. A request that crashes mid-flight stops blocking its key after at most 5 minutes |
| Pagination | `?limit=` (max 100) and `?cursor=`; the response has `next_cursor` or `null` |
| Rate limits | `RateLimit-Limit`, `RateLimit-Remaining`, `RateLimit-Reset` on every response; `429` adds `Retry-After` |
| Tracing | `X-Request-Id` on every response. Send `traceparent` to join your own trace |
| Versioning | `/v1` changes only for breaking changes. Deprecated endpoints send `Deprecation` and `Sunset` headers for at least 12 months |
| Limits | 1 MB JSON body; 50 recipients per send call; 40 MB per attachment upload; 25 MB total message size by default |

### Errors

Errors are RFC 9457 problem documents. `reason` is stable and safe to branch on; `detail` is for people.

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
| 401 / 403 | `UNAUTHENTICATED`, `UNAUTHORIZED_SCOPE` | No |
| 409 | `IDEMPOTENCY_CONFLICT` | No |
| 413 | `MESSAGE_TOO_LARGE` (over the organization's message size limit, 25 MB by default) | No, reduce the size |
| 422 | `DOMAIN_NOT_VERIFIED`, `DOMAIN_NOT_ALIGNED`, `SUPPRESSED`, `CONTENT_REJECTED`, `COMPLIANCE_MISSING`, `MALWARE_DETECTED`, `SPAM_SCORE_TOO_HIGH` | No, fix the request |
| 429 | `RATE_LIMITED`, `QUOTA_EXCEEDED`, `SENDING_PAUSED` | Yes, after `Retry-After` |
| 503 | `UNAVAILABLE` (for example, the scanner is failing closed) | Yes, with backoff |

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
- Mixed results across recipients are reported per recipient in the response (`accepted[]`, `rejected[]` with reasons). Suppressed recipients do not fail the whole call.
- Attachments: upload with `POST /v1/attachments` (streamed, scanned), then pass `attachment_ids`.
- Marketing mail is sent through campaigns, not this endpoint.

## 4. Domains

1. `POST /v1/domains` `{"name":"acme.com"}` → status `pending`.
2. Either connect a DNS provider (`POST /v1/domains/{id}/dns-connection`) so Concord publishes the records, or read `GET /v1/domains/{id}/dns-plan` and publish them yourself.
3. Verification runs automatically; `POST /v1/domains/{id}/verify` forces a check. The domain becomes `active` when ownership, SPF, DKIM, DMARC, and the return path verify.

Details and the full record list are in [DNS.md](./DNS.md).

## 5. Webhooks

Create an endpoint with `POST /v1/webhooks` (`url`, `events[]`). Concord signs every delivery:

```http
X-Concord-Signature: t=1767225600,v1=5257a869e7ecebeda32affa62cdca3fa51cad7e77a0e56ff536d0ce8e108d8bd
X-Concord-Event-Id: evt_01JE…
```

Verify: compute `HMAC-SHA256(secret, t + "." + raw_body)`, compare in constant time with `v1`, and reject timestamps older than 5 minutes. Use `X-Concord-Event-Id` to de-duplicate; delivery is at least once.

| Event | When |
| :--- | :--- |
| `email.queued`, `email.sent`, `email.delivered` | Accepted, handed to the remote server, accepted by the remote server |
| `email.deferred`, `email.bounced` | Temporary failure (will retry); permanent failure (address suppressed if hard) |
| `email.complained`, `email.unsubscribed` | Feedback-loop complaint; one-click or link unsubscribe |
| `email.opened`, `email.clicked` | Tracking events, with `bot_or_mpp: true` when a scanner or privacy proxy caused them |
| `email.inbound_parsed` | An inbound route matched ([INBOX.md](./INBOX.md)) |
| `domain.verified`, `domain.dns_degraded` | Domain status changes |
| `sending.paused`, `sending.resumed` | A circuit breaker tripped or was cleared |

- Respond with any `2xx` within 10 s. Other responses retry at 10 s, 1 min, 10 min, 1 h, 6 h, then move to the dead-letter queue after 72 h.
- Replay from the console or `POST /v1/webhooks/deliveries/{id}/replay`.
- Endpoint URLs must be HTTPS on a public address; private and link-local ranges are refused. An endpoint that fails for 72 h is disabled and the organization is notified.

## 6. Sandbox

Requests with a `concord_test_` key run the full pipeline (validation, rendering, policy, scanning, webhooks) but never leave the platform. Magic recipients produce deterministic outcomes:

| Recipient | Result |
| :--- | :--- |
| `delivered@sandbox.concord.dev` | `email.delivered` |
| `bounce@sandbox.concord.dev` | `email.bounced` (hard) and a sandbox suppression entry |
| `defer@sandbox.concord.dev` | `email.deferred`, then delivered |
| `complaint@sandbox.concord.dev` | `email.delivered`, then `email.complained` |

Sandbox data is isolated from live data and purged after 7 days.

## 7. Privacy and account endpoints

`DELETE /v1/privacy/erase`, `GET /v1/privacy/export`, `GET /v1/audit-logs`, `GET /v1/usage`, and `DELETE /v1/orgs/{orgId}` are described in [COMPLIANCE.md §2](./COMPLIANCE.md#2-data-subject-rights). They require the `owner` or `admin` role.
