# Testing & Linting Guide

> Decision: [ADR-020](./adr/ADR-020-testing-and-linting-toolchain.md) · Configs: [`.golangci.yml`](../.golangci.yml) · [`.testcoverage.yml`](../.testcoverage.yml) · [`lefthook.yml`](../lefthook.yml)

## 1. Commands

| Command | What it runs |
| :--- | :--- |
| `make lint` | golangci-lint v2 (incl. gofumpt/gci), buf lint + format check, squawk, actionlint, markdownlint |
| `make test` | `go test -race -shuffle=on -count=1 -coverprofile=… ./...` (unit only, `-short`) |
| `make test-integration` | `go test -tags=integration -race ./...` (testcontainers; needs Docker) |
| `make fuzz FUZZTIME=30s` | Runs every `Fuzz*` target for `FUZZTIME` |
| `make mcp-conformance` | `go test -tags=conformance -race ./cmd/mcp/...`: concord-mcp against the official Go SDK client (no Docker, no network; part of `make preflight` and CI's `mcp-conformance` job) |
| `make e2e` | Runs `test/e2e` against the compose stack (`make images-local compose-up compose-wait` first); its ports, dev seed key and database URL (to read `audit_logs`) are the defaults |
| `make cover` | Merges the unit and integration profiles (`*.cov`) and enforces `.testcoverage.yml` |
| `make load-authenticate` | k6 against the core's `Authenticate` RPC (`LOAD_AUTH_RATE`, `LOAD_AUTH_DURATION`); nightly. The p99 < 2 ms budget is asserted from the core's own `rpc_server_call_duration_seconds` histogram (share within the 2 ms bucket >= 0.99, counted between setup and teardown); the client-side `http_req_waiting` p99 < 20 ms is only a sanity bound, since the Docker proxy and k6 add more noise than the budget |
| `make load-lib-test` | node unit test of the `/metrics` parser the k6 scenarios use (`test/load/metrics.test.js`) |
| `make load-smoke` / `make load` | k6 send-path scenarios in `test/load` against the compose stack, failing on an SLO breach (`LOAD_RATE`, `LOAD_DURATION` tune `make load`) |
| `make mutation` | gremlins on policy and tenancy packages |

## 2. Conventions

- **Table-driven tests** with named cases. `t.Parallel()` is the default (the `paralleltest` linter enforces it), and `t.Context()` provides cancellation (Go 1.24+).
- **Assertions:** `testify/require` for preconditions and `assert` for checks. No other assertion libraries.
- **Mocks:** only at the boundary of the unit under test, generated with `go.uber.org/mock/mockgen` (`//go:generate`). Prefer small fakes for simple interfaces.
- **Golden files** for MIME output, DNS plans, and tool schemas (`testdata/*.golden`, refreshed with `-update`).
- **No sleeps.** Use `testing/synctest` (Go 1.25+) for time-dependent code such as rate limiters, breakers, and the scheduler.
- **Build tags:** `integration` for container tests, `e2e` for the full stack and `conformance` for the MCP conformance suite. Unit tests must pass with `-short` and no network.
- **Test data:** never real customer data. EICAR is generated at runtime (never committed).

## 3. What each layer must cover

| Package area | Must-have tests |
| :--- | :--- |
| `internal/core/policy` | Every gate × pass/fail, combined precedence, reason → SMTP/HTTP/MCP mapping; mutation score ≥ 80% |
| `internal/core/tenancy` | RLS isolation (integration, real PG), `WithTenantTx` resets context, system-role restrictions |
| `internal/core/message` | Header injection, MIME golden files, size limits, idempotency, outbox fallback (NATS down via testcontainers pause) |
| `internal/smtpd` | Fuzz command/DATA parser; smuggling vectors; STARTTLS required before AUTH; lockout; streaming backpressure |
| `internal/core/domain`, `internal/core/dnsprovider`, `internal/core/dnszone` | SPF lookup counter; SPF merge table tests and fuzzing (`FuzzMergeSPF`); zone diff fuzzing that proves an apply never deletes a record Concord does not own (`FuzzDiffNeverDeletesForeignRecords`); `porttest.RunDNSZoneClientSuite` over the memory driver, a fake libdns provider and an `httptest` fake of the Cloudflare API; TXT quoting fuzz (`FuzzTXTRoundTrip`); credential never-leak tests over logs, errors and results; tenant isolation. Planned: DKIM rotation state machine, PowerDNS-backed contract runs |
| `internal/inbox/search` | AST parser fuzz, filter compilation golden files, tenant token scoping |
| `internal/tools` | Schema golden files (Anthropic/OpenAI/JSON Schema), scope and budget enforcement, untrusted-content wrapping, MCP conformance |
| `internal/delivery` | Bounce classification table (RFC 3463 corpus), webhook HMAC verification, VERP encode/decode round-trip (fuzz) |

## 4. Coverage policy (enforced in CI)

| Scope | Threshold |
| :--- | :--- |
| Total (merged unit + integration) | **≥ 85%** |
| `internal/core/policy/**`, `internal/core/tenancy/**`, `internal/core/keys/local`, `internal/core/blob/envelope`, `internal/smtpd/**` | **≥ 95%** per package |
| Any other package | ≥ 75% per package |
| PR diff | Total may not drop > 0.5% vs `main` |

Excluded: `gen/**`, `**/mocks/**`, `cmd/**/main.go`, `**/*_string.go`.

## 5. End-to-end scenarios (`test/e2e`)

Built (`TestEveryEntryPointDelivers`, against the compose stack): one message each through REST `POST /v1/send/transactional`, the REST tool call `send_transactional:invoke`, MCP over Streamable HTTP, and SMTP submission (STARTTLS + AUTH), each found in Mailpit with its headers.

`TestAgentLoopOverMCP` (the Phase 5 exit scenario) creates a `concord_mcp_` key and a pending domain over the REST API, then as an MCP client runs `domains.verify_dns`, `send.transactional` (to Mailpit through the compose relay, nothing leaves the stack), `messages.get_status`, and a second send that exceeds the key's budget (the stack sets `CONCORD_MCP_HOURLY_BUDGET=5`; each send has 3 recipients). It asserts the typed `QUOTA_EXCEEDED` error with `retry_after` and, reading `audit_logs` with `CONCORD_E2E_DATABASE_URL` (the compose `postgres` role), one `mcp.tool_call` row per call including the `PENDING` rows written before each send. It verifies the pending domain, not the seed domain, because `example.test` never resolves and verifying it would degrade it for the rest of the suite. Without `CONCORD_E2E_DATABASE_URL` the audit assertions are skipped locally and fail in CI.

### MCP conformance (`cmd/mcp/conformance_test.go`, tag `conformance`)

The reference client is the official Go SDK client (`github.com/modelcontextprotocol/go-sdk`, pinned in `go.mod` and `go.sum`). The server is the real concord-mcp wiring (`setup` and the shared service bootstrap) on a loopback listener in front of the fake core, so the suite needs no Docker and no network. It covers `initialize` and capabilities, `tools/list` (every input and output schema resolves as a JSON Schema object, and only the tools of the credential's scopes are listed), `tools/call` (output matches its schema, typed errors `INVALID_ARGUMENT`, `NOT_FOUND` and budget exhaustion, an unknown tool as a protocol error), the `401` with `WWW-Authenticate: Bearer resource_metadata=…` for missing, unknown, revoked, wrong-kind and refresh tokens, the RFC 9728 metadata, OAuth access tokens for this and another resource, the Origin check, session binding, `DELETE`, unknown sessions and an unsupported `MCP-Protocol-Version`.

The official `@modelcontextprotocol/conformance` suite was evaluated and not used: its server scenarios call fixture tools (`test_simple_text`, `test_image_content`, …) that only its own reference server has, and its CLI cannot send a bearer token, so against an authenticated server every scenario stops at the `401`.

Planned (the target suite):

1. Create org → add domain (test zone on PowerDNS) → automatic DNS publish → domain `active`.
2. Send via REST → received in Mailpit → `go-msgauth` verifies DKIM (RSA + Ed25519) and DMARC alignment.
3. Send via SMTP 587 (STARTTLS + AUTH) and 465 → same assertions; bare-LF payload → `550`.
4. Sandbox recipients: `bounce@` → suppression + webhook; `complaint@` → breaker counter.
5. Inbound: SMTP to MX → IMAP fetch; EICAR → rejected; spam sample → Junk.
6. MCP: the OAuth flow, then the same agent loop with an OAuth access token (the loop above uses a `concord_mcp_` key).
7. Cross-tenant: every API, SMTP, and MCP surface with org B credentials against org A resources → denied.

## 6. Linting summary

See [`.golangci.yml`](../.golangci.yml). Highlights:

- `depguard` enforces the Mail Core boundary (ADR-013) and bans `math/rand` in crypto paths, `log` (use `slog`), and `github.com/pkg/errors`.
- `sloglint` enforces key-value pairs only, snake_case keys, and static messages.
- `gosec` is on with no blanket excludes. Any `//nolint` needs a linter name and a justification (`nolintlint`).
