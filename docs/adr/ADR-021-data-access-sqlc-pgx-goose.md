# ADR-021: Data Access — sqlc + pgx/v5, goose Migrations, squawk Linting

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

The Mail Core owns a large PostgreSQL 18 schema with RLS, partitioning, and hot paths. We want type-safe queries without ORM magic, zero reflection on hot paths, and migrations that cannot lock production tables by accident.

## Decision

1. **`sqlc`** generates type-safe Go code from hand-written SQL (`internal/core/store/queries/*.sql`) targeting **`pgx/v5`**. Every query is reviewable SQL, and `sqlc vet` with custom rules (for example "tenant tables must be accessed inside `WithTenantTx`") runs in CI.
2. **`pgxpool`** with `WithTenantTx(ctx, orgID, fn)`, which issues `SET LOCAL app.current_org_id` (ADR-003), is the only way to obtain a transaction on tenant tables.
3. **`goose`** versioned SQL migrations embedded in `concordctl` (`embed.FS`), run as a Kubernetes `Job` (Argo CD `PreSync` hook) using the `concord_migrator` role. Migrations must be **expand/contract** (backward compatible with the previous release) so canary rollouts never break.
4. **`squawk`** lints every migration in CI (blocks `ADD COLUMN ... DEFAULT` volatile defaults on large tables, non-concurrent index creation, `NOT NULL` without a check-constraint dance, and so on).

## Alternatives Considered

- **GORM / ent:** Faster CRUD scaffolding, but reflection-heavy, generated SQL is hard to review, and RLS/partitioning are awkward.
- **Atlas:** Excellent declarative migrations, but some linting features moved to paid tiers; goose + squawk is fully open source and simple.
- **golang-migrate:** Comparable. goose was chosen for Go-function migrations (data backfills) and embedding ergonomics.

## Consequences

- **Positive:** Compile-time-checked queries, zero ORM overhead, safe online migrations, and migrations run automatically before each rollout.
- **Negative / Mitigations:** More SQL to write by hand, mitigated by sqlc's generated code and query review in PRs.
