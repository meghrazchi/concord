# Testing & Linting Guide

> Decision: [ADR-020](./adr/ADR-020-testing-and-linting-toolchain.md) · Configs: [`.golangci.yml`](../.golangci.yml) · [`.testcoverage.yml`](../.testcoverage.yml) · [`lefthook.yml`](../lefthook.yml)

## 1. Commands

| Command | What it runs |
| :--- | :--- |
| `make lint` | golangci-lint v2 (incl. gofumpt/gci), buf lint + format check, squawk, actionlint, markdownlint |
| `make test` | `go test -race -shuffle=on -count=1 -coverprofile=… ./...` (unit only, `-short`) |
| `make test-integration` | `go test -tags=integration -race ./...` (testcontainers; needs Docker) |
| `make fuzz FUZZTIME=30s` | Runs every `Fuzz*` target for `FUZZTIME` |
| `make e2e` | Runs `test/e2e` against the compose stack (`make images-local compose-up compose-wait` first); its ports and dev seed key are the defaults |
| `make cover` | Merges the unit and integration profiles (`*.cov`) and enforces `.testcoverage.yml` |
| `make load-smoke` / `make load` | k6 send-path scenarios in `test/load` against the compose stack, failing on an SLO breach (`LOAD_RATE`, `LOAD_DURATION` tune `make load`) |
| `make mutation` | gremlins on policy and tenancy packages |

## 2. Conventions

- **Table-driven tests** with named cases. `t.Parallel()` is the default (the `paralleltest` linter enforces it), and `t.Context()` provides cancellation (Go 1.24+).
- **Assertions:** `testify/require` for preconditions and `assert` for checks. No other assertion libraries.
- **Mocks:** only at the boundary of the unit under test, generated with `go.uber.org/mock/mockgen` (`//go:generate`). Prefer small fakes for simple interfaces.
- **Golden files** for MIME output, DNS plans, and tool schemas (`testdata/*.golden`, refreshed with `-update`).
- **No sleeps.** Use `testing/synctest` (Go 1.25+) for time-dependent code such as rate limiters, breakers, and the scheduler.
- **Build tags:** `integration` for container tests and `e2e` for the full stack. Unit tests must pass with `-short` and no network.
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

Planned (the target suite):

1. Create org → add domain (test zone on PowerDNS) → automatic DNS publish → domain `active`.
2. Send via REST → received in Mailpit → `go-msgauth` verifies DKIM (RSA + Ed25519) and DMARC alignment.
3. Send via SMTP 587 (STARTTLS + AUTH) and 465 → same assertions; bare-LF payload → `550`.
4. Sandbox recipients: `bounce@` → suppression + webhook; `complaint@` → breaker counter.
5. Inbound: SMTP to MX → IMAP fetch; EICAR → rejected; spam sample → Junk.
6. MCP: OAuth flow → `domains.verify_dns` → `send.transactional` → `messages.get_status`; budget exhaustion → typed error.
7. Cross-tenant: every API, SMTP, and MCP surface with org B credentials against org A resources → denied.

## 6. Linting summary

See [`.golangci.yml`](../.golangci.yml). Highlights:

- `depguard` enforces the Mail Core boundary (ADR-013) and bans `math/rand` in crypto paths, `log` (use `slog`), and `github.com/pkg/errors`.
- `sloglint` enforces key-value pairs only, snake_case keys, and static messages.
- `gosec` is on with no blanket excludes. Any `//nolint` needs a linter name and a justification (`nolintlint`).
