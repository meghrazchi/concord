# Concord — notes for Claude

Concord is a multi-tenant email platform. The Go **Mail Core** (`concord-core`) is the only owner of tenant state and send policy. Every other service is an adapter that calls it over ConnectRPC (ADR-013).

## Before changing code

- Read the relevant ADR in `docs/adr/` and the guide in `docs/`. Operations and DR are in `docs/OPERATIONS.md`; privacy, retention, and abuse handling are in `docs/COMPLIANCE.md`.
- Use the project skills in `.claude/skills/`: `go-service` and `architecture` (always for Go), `testing` (before calling any change done), `api-design` (endpoints, proto, webhooks, SDK), `mcp-tools` (anything an agent can call), `data-access` (SQL, migrations, stores), `security`, `scalability`, `observability`, `deliverability` (any send path, DNS, or template change), `git-flow` (branches, commits, releases), `failure-prevention` (whenever anything fails and is fixed: guard the whole class so it cannot recur), `naming` (always: meaningful names, readable and modular code).

## Hard rules

- Never import `internal/core/...` outside `cmd/core` (depguard).
- Every outbound message passes `internal/core/policy`. No bypasses.
- No PII or secrets in logs, metrics, or traces.
- Proto changes must pass `buf breaking`. Migrations must be expand/contract and squawk-clean.
- Never bypass git hooks (`--no-verify`, `core.hooksPath`). Run `make preflight` before every push; it mirrors CI.
- Nothing is configured by hand: DNS goes in `deploy/dns`, infra in `deploy/infra`, cluster state in `deploy/gitops`.

## Commands

`make setup` (installs hooks) · `make preflight` · `make generate` · `make lint` · `make test` · `make test-integration` · `make fuzz` · `make e2e` · `make cover` · `make dev`
