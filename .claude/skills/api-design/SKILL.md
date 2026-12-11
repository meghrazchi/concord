---
name: api-design
description: Public integration surface rules for Concord — REST endpoints, ConnectRPC contracts, errors (problem+json with stable reason codes), idempotency, pagination, rate-limit headers, versioning and deprecation, authentication, webhooks (HMAC signing), OpenAPI, and the Go SDK in pkg/. Use when adding or changing any endpoint, proto message, webhook event, SDK method, or anything another application integrates with.
---

# Concord API design rules

The guides are [docs/API.md](../../../docs/API.md) and [PLAN.md §5](../../../PLAN.md#5-contracts-mail-core-api-public-rest-mcp--tool-calling). This skill is the checklist.

## Contracts first

1. Change `proto/concord/core/v1/*.proto` first. Add fields; never renumber, rename, or change a type (`buf breaking` blocks it). Every message and field has a comment.
2. `make generate`, commit `gen/`.
3. Validation is done in the Mail Core (`internal/core/...`), not only in the adapter, because every channel reaches the core.

## REST conventions (concord-api)

| Topic | Rule |
| :--- | :--- |
| Paths | `/v1/<plural-resource>`, `/{id}`, custom actions as `POST /v1/<resource>/{id}:verb` or a sub-path. Lowercase, hyphenated |
| IDs | Prefixed opaque strings (`msg_`, `dom_`, `key_`, `org_`), never sequential |
| Auth | `Authorization: Bearer <key>`; resolve with the core's `CredentialService.Authenticate`; check the scope for the route before calling the core |
| Errors | RFC 9457 `application/problem+json` with `type`, `title`, `status`, `detail`, `reason`, `request_id`. `reason` comes from the shared reason table and is identical on SMTP and MCP. In OpenAPI it is an extensible enum (`x-extensible-enum`, never a closed `enum`), so adding a code is not breaking; clients must tolerate unknown reasons. Declare any response enum meant to grow the same way (`TestProblemReasonIsExtensibleEnum` guards `reason`) |
| Idempotency | `Idempotency-Key` required on `POST` that creates or sends; same key + same body → same response for 24 h; different body → `409 IDEMPOTENCY_CONFLICT` |
| Pagination | `limit` (default 50, max 100) + opaque `cursor`; response `{ "data": [...], "next_cursor": "..." }` |
| Rate limits | `RateLimit-Limit`, `RateLimit-Remaining`, `RateLimit-Reset` on every response; `Retry-After` on `429` and `503` |
| Request IDs | Accept or generate `X-Request-Id`; echo it; put it in logs and problem documents |
| Limits | `http.MaxBytesReader` on every body (1 MB JSON default); `DisallowUnknownFields` on decode; strict content type |
| Timeouts | `ReadHeaderTimeout`, `ReadTimeout`, `WriteTimeout`, `IdleTimeout` on every server; per-request deadline when calling the core |
| Versioning | Breaking change → new path version. Deprecation: `Deprecation` and `Sunset` headers ≥ 12 months |
| Security headers | `Strict-Transport-Security`, `X-Content-Type-Options: nosniff`, `Cache-Control: no-store` on authenticated responses |

## Webhooks

- Signature: `X-Concord-Signature: t=<unix>,v1=<hex HMAC-SHA256(secret, t + "." + body)>`; `X-Concord-Event-Id` for de-duplication.
- Receivers verify with constant-time comparison and a 5-minute tolerance. `pkg/webhook` provides `Verify` and is the reference implementation; docs and SDKs point to it.
- Delivery is at least once; payloads are versioned (`"version": "2026-12-01"`).
- Outbound requests to customer URLs go through the SSRF-safe HTTP client (public addresses only, checked on the connected IP).

## Integration kit (`pkg/`)

- `pkg/` is the **only** public Go API. It may not import `internal/`. Breaking changes follow SemVer.
- `pkg/concord`: a small REST client (functional options, `context` on every call, typed errors exposing `Reason`, automatic `Idempotency-Key`, retries only on `429`/`503` with `Retry-After`).
- `pkg/webhook`: signature generation and verification.
- Every public function has a doc comment and an `Example` test that compiles.

## Review checklist

- [ ] Proto change is additive and documented; `gen/` regenerated.
- [ ] Scope checked, input bounded, errors mapped to a reason code.
- [ ] Idempotency, pagination, and rate-limit headers follow the table.
- [ ] OpenAPI and `docs/API.md` updated; `CHANGELOG.md` entry under `[Unreleased]`.
- [ ] `internal/httpapi/openapi.json` passes `scripts/check-openapi-breaking.sh` (oasdiff against the last release on main; preflight and CI run it).
- [ ] SDK and examples updated if the public surface changed.
