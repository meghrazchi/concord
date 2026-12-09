---
name: go-service
description: Conventions for writing Go code in the Concord monorepo — package layout, Mail Core boundary, ConnectRPC handlers, errors, context, configuration, graceful shutdown, testing and linting. Use when creating a new service or package, adding an RPC/endpoint/consumer, or writing/reviewing any Go code in this repo.
---

# Concord Go service conventions

## Layout & boundaries

The dependency rules and driver pattern are in the [`architecture` skill](../architecture/SKILL.md); API, MCP, data-access, testing, and git-flow rules have their own skills.

- One binary per directory in `cmd/<service>`. `main.go` only wires dependencies: parse config, `telemetry.Init`, construct, `server.Run(ctx)`.
- Domain logic for the Mail Core lives in `internal/core/...` and is imported **only** by `cmd/core` (depguard enforced). Adapters use `gen/concord/core/v1/corev1connect` clients.
- Shared infrastructure lives in `internal/platform/...` and must not import from `internal/core`.
- Interfaces are defined where they are consumed, kept small, and placed in the consumer's package.

## APIs

- Contracts start in `proto/concord/core/v1/*.proto`. Run `make generate`, then implement the generated handler interface. Input validation lives in the Mail Core use cases (every channel reaches them), not only in adapters.
- Map domain errors to `connect.NewError(code, err)` with `ErrorInfo{reason}` details. Adapters translate reason codes to HTTP, SMTP, or MCP.
- Mutating RPCs take an `idempotency_key`. Handlers must be safe to retry.

## Go style

- Names follow the [`naming` skill](../naming/SKILL.md): meaningful words for anything that lives beyond a few lines, verbs for functions, `is`/`has`/`can` for booleans (`varnamelen`, `revive`, `predeclared` enforce it).
- Go 1.26+, `gofumpt` + `gci` formatting, golangci-lint v2 clean, no `//nolint` without a specific linter and reason.
- `context.Context` is the first parameter. Never store it in structs. Every I/O call gets a deadline.
- Errors: wrap with `fmt.Errorf("op: %w", err)`, compare with `errors.Is/As`, use sentinel `var ErrX = errors.New(...)` for domain cases. No panics outside `main` init.
- Config via `caarlos0/env` structs with `required` and validated defaults. Fail fast at boot.
- Concurrency: `errgroup` with context, bounded worker pools, no goroutine without an owner and an exit path. Use `sync.Pool` for big buffers.
- Logging via the injected `*slog.Logger` (no globals), following the observability skill.
- Time comes from an injected clock (or `testing/synctest` in tests), never `time.Now()` in policy logic.

## Lifecycle

- `signal.NotifyContext(ctx, SIGTERM, SIGINT)`. On cancel: readiness becomes false, wait 5 s, stop listeners, drain within the budget, flush telemetry.
- Health: `/livez` (process ok) and `/readyz` (dependencies reachable; core reachable for adapters).

## Tests (see docs/TESTING.md)

- Table-driven, `t.Parallel()`, `require`/`assert`, mocks via `mockgen` only at boundaries.
- Integration tests use the `//go:build integration` tag and testcontainers.
- Parsers get `Fuzz*` targets with seed corpora in `testdata/fuzz`.
- Before you finish: `make lint test` must pass, and coverage thresholds must hold (`make cover`).

## Adding a new service checklist

1. `cmd/<name>/main.go`, Helm chart `deploy/charts/<name>`, values in each `deploy/gitops/envs/*`.
2. Istio AuthorizationPolicy + Cilium policy, plus a core RPC allow-list entry if it calls the core.
3. SLO file, dashboard, alert rules, runbook.
4. Add it to the ko build (`./cmd/...` picks it up automatically) and to the e2e compose file.
5. Add or update an ADR if it introduces a new technology.
