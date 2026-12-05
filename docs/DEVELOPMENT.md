# Development Guide — Local Setup & Daily Workflow

> Related: [CLAUDE.md](../CLAUDE.md) · [TESTING.md](./TESTING.md) · [CI_CD.md](./CI_CD.md) · [`go-service` skill](../.claude/skills/go-service/SKILL.md) · [CONTRIBUTING.md](../CONTRIBUTING.md)
>
> **Status:** Phase 0 is in progress ([PLAN.md §6](../PLAN.md#6-implementation-roadmap)). What works today: the Go module and pinned tools, the Mail Core contracts in `proto/concord/core/v1` (with generated code in `gen/`), the shared `internal/platform` packages, the Mail Core domain model, ports, contract suites and in-memory store, and every `cmd/*` binary as a runnable shell with health, metrics, and graceful shutdown. Targets that need the compose stack (`make dev`, `make e2e`, `make compose-*`), Helm charts, or the `scripts/` they call do not work yet; this guide marks them as planned.

## 1. Prerequisites

| Tool | Version | Notes |
| :--- | :--- | :--- |
| Go | 1.26.0+ | `go.mod` says `go 1.26.0` (the minimum language version) and `toolchain go1.26.11` (the patched release CI, release builds and `govulncheck` use; bump it with each Go security release). With `GOTOOLCHAIN=auto` an older local Go downloads that toolchain. Most Go tools are pinned as `tool` directives in `go.mod` and need no separate install |
| golangci-lint | v2.15.0 | Install the release binary (the project recommends against building it as a module tool). CI pins the same version |
| ko | v0.19+ | Only for `make images-local` |
| Docker | Recent, with Compose v2 | 8 GB of memory for the full stack |
| Node.js + pnpm | Current LTS | Only for `web/` |
| make, git | Any recent | |

Run `make setup` once. It runs `go tool lefthook install` to install the git hooks. Go tools are downloaded on first use of `go tool <name>`.

## 2. First run

What works today:

```bash
git clone <repo> && cd concord
make setup
make generate lint test
go run ./cmd/core        # Mail Core with the in-memory store: public :8080, admin :9090
curl -s localhost:9090/readyz   # {"status":"ok","checks":{"store":"ok"}}
```

Planned (the compose stack does not exist yet):

```bash
make dev          # compose stack + all services with live reload; ready in under 60 s
```

`make dev` starts PostgreSQL, NATS, Valkey, SeaweedFS, ClamAV, Meilisearch, Stalwart, KumoMTA, Unbound, PowerDNS (a local authoritative server for test zones), and Mailpit, runs migrations, seeds a demo organization, and prints its credentials.

| URL | What |
| :--- | :--- |
| `http://localhost:8080` | `concord-api` |
| `http://localhost:8081/mcp` | `concord-mcp` |
| `localhost:4650` / `localhost:5870` | `concord-smtp` (465 / 587 equivalents, self-signed certificate) |
| `http://localhost:5173` | Console and webmail (Vite dev server) |
| `http://localhost:8025` | Mailpit: every outbound message lands here. Nothing leaves your machine |
| `http://localhost:3000` | Grafana with local traces, logs, and metrics |

Send a first message (planned; `concordctl send` is not implemented yet):

```bash
go run ./cmd/concordctl send --api http://localhost:8080 --key "$DEMO_KEY" \
  --from hello@acme.test --to ana@example.test --subject "Hello" --text "It works"
```

For work on Helm charts, policies, or rollouts, use `tilt up`, which runs the same services in a local kind cluster.

## 3. Configuration

Every service reads its configuration from environment variables with the `CONCORD_` prefix (`internal/platform/config`). Values are validated at startup; a bad value exits with status 2 and an error that names the variable. Nothing is read from files.

| Variable | Default | Meaning |
| :--- | :--- | :--- |
| `CONCORD_ENV` | `dev` | `dev`, `staging`, or `prod` |
| `CONCORD_SERVICE_NAME` | Set by each binary (`concord-core`, `concord-api`, …) | Service name in logs, traces, and metrics |
| `CONCORD_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, or `error` |
| `CONCORD_HTTP_ADDR` | `:8080` | Public listener (HTTP/1.1 and h2c) |
| `CONCORD_ADMIN_ADDR` | `:9090` | Admin listener: `/livez`, `/readyz`, `/metrics`. Must differ from `CONCORD_HTTP_ADDR` |
| `CONCORD_OTLP_ENDPOINT` | empty | OTLP collector. Empty disables trace export; Prometheus metrics on `/metrics` are always on |
| `CONCORD_OTLP_PROTOCOL` | `grpc` | `grpc` (endpoint is `host:port`) or `http/protobuf` (endpoint is an `http(s)://` URL) |
| `CONCORD_OTLP_INSECURE` | `false` | Plaintext OTLP. Rejected when `CONCORD_ENV=prod` |
| `CONCORD_SHUTDOWN_DRAIN_DELAY` | `5s` | After SIGTERM, `/readyz` returns 503 for this long before listeners close (0 to 1m) |
| `CONCORD_SHUTDOWN_TIMEOUT` | `30s` | Budget for draining in-flight requests and flushing telemetry (up to 5m) |

`concord-core` adds its driver selection ([architecture skill](../.claude/skills/architecture/SKILL.md)):

| Variable | Default | Values today |
| :--- | :--- | :--- |
| `CONCORD_STORE_DRIVER` | `memory` | `memory` (not allowed with `CONCORD_ENV=prod`); `postgres` (PostgreSQL 18 with row-level security; needs `CONCORD_DATABASE_URL` and a schema applied by `concord-core migrate`) |
| `CONCORD_RATELIMIT_DRIVER` | `memory` | `memory` (per-instance counters; not allowed with `CONCORD_ENV=prod`); `valkey` is accepted by validation but not implemented yet |
| `CONCORD_DISPATCH_DRIVER` | empty | `inline` and `nats` are planned; selecting one fails at startup until it exists |
| `CONCORD_KEYS_DRIVER` | empty | `memory` (ephemeral key encryption key, ciphertexts are unreadable after a restart; not allowed with `CONCORD_ENV=prod`); `local` and `openbao` are planned and fail at startup until they exist |
| `CONCORD_BLOB_DRIVER` | `memory` | `memory` (raw message content kept in process memory; not allowed with `CONCORD_ENV=prod`); `postgres` (table `message_blobs` under tenant row-level security; needs `CONCORD_DATABASE_URL`); `s3` (S3-compatible object storage) is planned and fails at startup until it exists |
| `CONCORD_DATABASE_URL` | empty | PostgreSQL connection string for the `postgres` drivers, connecting as `concord_app`. Required when either postgres driver is selected; never logged. Put the password in a mounted `PGPASSFILE`, not in the URL |
| `CONCORD_DATABASE_MAX_CONNS` | `20` | Pool size of the postgres drivers (1 to 1000) |
| `CONCORD_DATABASE_MIN_CONNS` | `0` | Idle connections kept open (0 to `CONCORD_DATABASE_MAX_CONNS`) |
| `CONCORD_DATABASE_MAX_CONN_LIFETIME` | `30m` | Connections are recycled after this long (plus up to 10% jitter) |
| `CONCORD_DATABASE_MAX_CONN_IDLE_TIME` | `5m` | Idle connections are closed after this long |
| `CONCORD_DATABASE_STATEMENT_TIMEOUT` | `5s` | Bound on every store statement (blob statements use 30s) |
| `CONCORD_DATABASE_CONNECT_TIMEOUT` | `5s` | Bound on dialing the server (a `connect_timeout` in the URL wins) |

Secrets are never passed in these variables; drivers that need credentials will read them from mounted files.

## 4. Repository map

The full layout is in [PLAN.md §2](../PLAN.md#2-monorepo-directory-blueprint-concord). The rule that matters most:

- `internal/core/**` is the Mail Core and may be imported only by `cmd/core`. Every other service reaches it through the generated ConnectRPC client in `gen/`. The linter enforces this ([ADR-013](./adr/ADR-013-separated-mail-core-and-api-first-contracts.md)).
- `internal/platform/**` is shared, boundary-safe library code.

## 5. Daily commands

| Task | Command |
| :--- | :--- |
| Regenerate code after editing `.proto` or `.sql` | `make generate` (CI fails if the result differs from what is committed) |
| Format and lint | `make fmt` · `make lint` |
| Unit tests | `make test` |
| Integration tests (containers) | `make test-integration` (no integration tests exist yet) |
| End-to-end tests against the compose stack | `make e2e` (planned) |
| Coverage with thresholds | `make cover` |
| Fuzz for 30 s per target | `make fuzz FUZZTIME=30s` |

The pre-commit hook runs formatters and fast linters on changed files; the pre-push hook runs the unit tests.

### Tooling notes

- Run `go tool <name>` for buf, protoc plugins, sqlc, gofumpt, gocovmerge, go-test-coverage, and lefthook. Their versions live in `go.mod`; `ci.yml`'s `BUF_VERSION` must equal the buf version there.
- Some tools are pinned to the newest release that still builds with Go 1.26.0 and shares a dependency graph with the others (buf v1.72.0, go-test-coverage v2.19.0, lefthook v2.1.8, `github.com/sudorandom/protoc-gen-connect-openapi` v0.25.7). Upgrade them together and run `make generate lint test` afterwards.
- actionlint and gremlins conflict with the module's dependencies, so the Makefile runs them with `go run <pkg>@<version>`. markdownlint runs through `npx`.
- Every external tool is a Makefile variable you can override: `GOLANGCI_LINT`, `ACTIONLINT`, `MARKDOWNLINT`, `SQUAWK`, `KO`, `GREMLINS`. Example: `make lint GOLANGCI_LINT=$(go env GOPATH)/bin/golangci-lint`.
- `make generate` skips sqlc and `make lint` skips squawk until queries and migrations exist. `make mutation` skips packages that do not exist yet.
- `make images-local` and CI pass `./cmd/*` to ko, because ko does not expand `./cmd/...` into several main packages.
- Coverage: `make test` writes `unit.cov`; `go tool go-test-coverage --config=.testcoverage.yml --profile=unit.cov` checks it. Paths in `.testcoverage.yml` are module-relative (`^gen/`, not the full import path).

## 6. Common changes

### Add or change a Mail Core RPC

1. Edit `proto/concord/core/v1/*.proto`. Add fields; never renumber or remove (`buf breaking` blocks it).
2. `make generate`.
3. Implement the handler in `internal/core/<package>`; register it in `cmd/core`.
4. Add the caller's SPIFFE identity to the RPC's allow-list and to the Istio `AuthorizationPolicy` in `deploy/policies`.
5. If the RPC should be an agent tool, register it in `internal/tools` and refresh the golden schema files (`go test ./internal/tools -update`).

### Add a migration

1. `go run ./cmd/concordctl migrate create <name>` creates a goose file in `internal/core/store/migrations`.
2. Follow expand/contract: this release adds; a later release removes. Set `lock_timeout`, create indexes `CONCURRENTLY`, and never rewrite a large table in one statement.
3. New tenant tables need `org_id`, an index on it, and the RLS policy in the same migration.
4. Add queries in `internal/core/store/queries/*.sql`, then `make generate`.

### Add a pre-send policy gate

Follow the [`deliverability` skill](../.claude/skills/deliverability/SKILL.md): add the gate in `internal/core/policy`, a stable reason code, its SMTP/HTTP/MCP mappings, table-driven tests for pass and fail, and a row in [DELIVERABILITY.md §2](./DELIVERABILITY.md#2-outbound-pre-send-policy-gates-blocking).

### Add a DNS provider

Implement the libdns interface wrapper in `internal/dnsctl/providers`, add it to the contract test suite (it runs against PowerDNS locally and a real test zone nightly), and document the token scope the customer must grant.

## 7. Debugging

- **Trace a message:** copy the `message_id` into Grafana → Explore → Tempo. The trace covers intake, queue, worker, and KumoMTA.
- **Logs:** `make compose-logs` or Grafana → Loki, filtered by `service` and `trace_id`. Logs never contain subjects, bodies, or full recipient addresses; use IDs.
- **Database:** connect as `concord_app` and `SET app.current_org_id = '<uuid>'` to see what a tenant sees. Without it you see no rows; that is RLS working.
- **Health and metrics:** every service serves `/livez`, `/readyz`, and `/metrics` on `CONCORD_ADMIN_ADDR`. During shutdown `/readyz` reports `draining`.
- **Profiles (planned):** each service will expose `pprof` on the admin port (localhost only); Pyroscope collects them continuously in the cluster.

## 8. Pull requests

- Branch from `develop` and open the pull request against it ([GIT_FLOW.md](./GIT_FLOW.md)); title in Conventional Commits form (`feat(smtp): …`).
- Keep a PR to one logical change. Include tests; coverage thresholds are enforced.
- Architecture or tool changes need an ADR in the same PR.
- CI must be green; one approving review plus CODEOWNERS; the merge queue runs the e2e suite before merging.
