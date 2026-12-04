# ADR-020: Testing & Linting Toolchain and Coverage Policy

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

Email software is full of parser edge cases (MIME, SMTP, DNS, DMARC XML, search filters) and security-critical policy logic (tenancy, suppression, domain ownership). Bugs here send spam, leak data, or lose mail. "Full coverage" must mean meaningful coverage, not just a vanity number.

## Decision

### Linting and formatting

- **golangci-lint v2** (`.golangci.yml`) with `gofumpt` and `gci` formatters. Linters: `govet`, `staticcheck`, `errcheck`, `gosec`, `revive`, `errorlint`, `wrapcheck` (adapters only), `bodyclose`, `noctx`, `sqlclosecheck`, `rowserrcheck`, `contextcheck`, `exhaustive`, `forcetypeassert`, `nilerr`, `nilnil`, `gocritic`, `depguard` (boundary rules, ADR-013), `sloglint`, `paralleltest`, `testifylint`, `usetesting`, `perfsprint`, `prealloc`, `misspell`, `gocognit`, `cyclop`.
- **buf lint/format/breaking** for protos, **squawk** for PostgreSQL migration safety, **sqlc vet**, **actionlint** + **zizmor** for workflows, **hadolint** for the remaining Dockerfiles, **markdownlint-cli2** for docs, **ESLint + Prettier + `tsc --noEmit`** for `web/`.
- **lefthook** pre-commit hooks run formatters and fast linters locally. CI runs the same pinned versions.

### Test pyramid

| Layer | Tooling | Scope |
| :--- | :--- | :--- |
| Unit | `testing` + `testify` (assertions only) + `go.uber.org/mock` (`mockgen`) | Pure logic, table-driven, `t.Parallel()`, `-race` always on |
| Property & fuzz | native `go test -fuzz` | MIME parser, SMTP command/DATA framing, search AST, SPF/DMARC parsers, Liquid sandbox, header injection guard |
| Integration | **testcontainers-go** (PostgreSQL 18, NATS, Valkey, SeaweedFS, Mailpit, ClamAV) | Repositories, RLS isolation, outbox relay, consumers |
| Contract | `buf breaking`, Connect client/server tests, MCP conformance | Core API and tool schemas |
| End-to-end | Docker Compose stack + Go e2e suite (`test/e2e`) + `swaks` | Full mail flows, DKIM/SPF/DMARC verification of received mail |
| Load | **k6** (`test/load`) | SLO regression budgets (p99 intake < 35 ms) on nightly |
| Mutation (nightly) | **gremlins** | Policy packages (`internal/core/policy`, `.../suppression`) to prove tests actually assert |

### Coverage policy

Configured in `.testcoverage.yml` and enforced by `vladopajic/go-test-coverage`:

- Total ≥ **85%**. Security and policy packages (`internal/core/policy/...`, `internal/core/tenancy/...`, `internal/platform/crypto/...`, `internal/smtp/...`) ≥ **95%**.
- Generated code (`gen/`), `cmd/` mains, and mocks are excluded.
- Coverage may not drop by more than 0.5% on a PR (diff check against `main`).
- Unit and integration coverage are merged with `go test -coverpkg=./... -covermode=atomic` plus `GOCOVERDIR` for e2e binary coverage.

## Alternatives Considered

- **Ginkgo/Gomega:** Expressive BDD style, but heavier than table-driven tests and non-idiomatic for most Go contributors.
- **In-memory fakes instead of containers:** Faster, but they miss RLS, `SKIP LOCKED`, and JetStream semantics that matter here.

## Consequences

- **Positive:** Parser and policy bugs are found before production. Tenancy isolation is proven against a real Postgres, and the coverage gate is strict where it matters.
- **Negative / Mitigations:** Integration tests are slower (~3–4 min), mitigated by container reuse per package, `-p` parallelism, and running them in a separate CI job.
