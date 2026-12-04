# Development Guide — Local Setup & Daily Workflow

> Related: [CLAUDE.md](../CLAUDE.md) · [TESTING.md](./TESTING.md) · [CI_CD.md](./CI_CD.md) · [`go-service` skill](../.claude/skills/go-service/SKILL.md) · [CONTRIBUTING.md](../CONTRIBUTING.md)
>
> **Status:** this guide describes the workflow that Phase 0 delivers. The Makefile targets exist; the scripts, compose files, and Go code they call are created in Phase 0 ([PLAN.md §6](../PLAN.md#6-implementation-roadmap)).

## 1. Prerequisites

| Tool | Version | Notes |
| :--- | :--- | :--- |
| Go | 1.26+ | Other Go tools are pinned as `tool` directives in `go.mod` and need no separate install |
| Docker | Recent, with Compose v2 | 8 GB of memory for the full stack |
| Node.js + pnpm | Current LTS | Only for `web/` |
| make, git | Any recent | |

Run `make setup` once. It installs the git hooks (lefthook), downloads Go tools, and checks versions.

## 2. First run

```bash
git clone <repo> && cd concord
make setup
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

Send a first message:

```bash
go run ./cmd/concordctl send --api http://localhost:8080 --key "$DEMO_KEY" \
  --from hello@acme.test --to ana@example.test --subject "Hello" --text "It works"
```

For work on Helm charts, policies, or rollouts, use `tilt up`, which runs the same services in a local kind cluster.

## 3. Repository map

The full layout is in [PLAN.md §2](../PLAN.md#2-monorepo-directory-blueprint-concord). The rule that matters most:

- `internal/core/**` is the Mail Core and may be imported only by `cmd/core`. Every other service reaches it through the generated ConnectRPC client in `gen/`. The linter enforces this ([ADR-013](./adr/ADR-013-separated-mail-core-and-api-first-contracts.md)).
- `internal/platform/**` is shared, boundary-safe library code.

## 4. Daily commands

| Task | Command |
| :--- | :--- |
| Regenerate code after editing `.proto` or `.sql` | `make generate` (CI fails if the result differs from what is committed) |
| Format and lint | `make fmt` · `make lint` |
| Unit tests | `make test` |
| Integration tests (containers) | `make test-integration` |
| End-to-end tests against the compose stack | `make e2e` |
| Coverage with thresholds | `make cover` |
| Fuzz for 30 s per target | `make fuzz FUZZTIME=30s` |

The pre-commit hook runs formatters and fast linters on changed files; the pre-push hook runs `make lint test`.

## 5. Common changes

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

## 6. Debugging

- **Trace a message:** copy the `message_id` into Grafana → Explore → Tempo. The trace covers intake, queue, worker, and KumoMTA.
- **Logs:** `make compose-logs` or Grafana → Loki, filtered by `service` and `trace_id`. Logs never contain subjects, bodies, or full recipient addresses; use IDs.
- **Database:** connect as `concord_app` and `SET app.current_org_id = '<uuid>'` to see what a tenant sees. Without it you see no rows; that is RLS working.
- **Profiles:** each service exposes `pprof` on the admin port (localhost only); Pyroscope collects them continuously in the cluster.

## 7. Pull requests

- Branch from `main`; title in Conventional Commits form (`feat(smtp): …`), because Release Please builds the changelog from it.
- Keep a PR to one logical change. Include tests; coverage thresholds are enforced.
- Architecture or tool changes need an ADR in the same PR.
- CI must be green; one approving review plus CODEOWNERS; the merge queue runs the e2e suite before merging.
