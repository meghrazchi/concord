---
name: data-access
description: Rules for Concord's data layer — PostgreSQL schema and goose migrations (expand/contract, squawk), sqlc queries, pgx pools, row-level security with per-transaction tenant context, idempotency, and the store port drivers (memory and postgres). Use when adding a table, column, index, migration, SQL query, or store method, or when reviewing tenant isolation.
---

# Concord data-access rules

Read [ADR-003](../../../docs/adr/ADR-003-multi-tenant-b2b-isolation-postgres-rls.md), [ADR-021](../../../docs/adr/ADR-021-data-access-sqlc-pgx-goose.md), and the schema in [PLAN.md §3](../../../PLAN.md#3-full-postgresql-18-multi-tenant-rls-schema).

## Tenant isolation (non-negotiable)

- Every tenant table has `org_id UUID NOT NULL`, an index starting with `org_id`, `ENABLE` **and** `FORCE ROW LEVEL SECURITY`, and the `tenant_isolation` policy using `current_app_org_id()`.
- All tenant queries run inside `WithTenantTx(ctx, orgID, fn)`, which opens a transaction and runs `SELECT set_config('app.current_org_id', $1, true)` (transaction-local, safe with PgBouncer transaction pooling). Never `SET` without `LOCAL`/`true`.
- The application role (`concord_app`) is not the table owner and has no `BYPASSRLS`. Migrations run as `concord_migrator`.
- Queries still include `org_id = $1` explicitly (defence in depth and better plans). sqlc lint rejects tenant queries without it.
- Platform tables (no `org_id`) are reached only through dedicated roles and code paths, never by `concord_app`.

## Migrations (goose, `internal/core/store/postgres/migrations`)

- File name `NNNNN_description.sql` with `-- +goose Up` / `-- +goose Down`. Embedded with `//go:embed` and run by `concordctl migrate up`.
- Expand/contract: add nullable columns or new tables first; backfill in batches in a separate migration or job; enforce `NOT NULL` or drop old columns only in a later release.
- Start with `SET lock_timeout = '5s';`. Create indexes `CONCURRENTLY` (in their own migration with `-- +goose NO TRANSACTION`). No volatile defaults on large tables. squawk must pass.
- A concurrent index build runs without `lock_timeout` (it waits for every older transaction; `statement_timeout` bounds it) and is preceded by a step that drops an invalid leftover of the same index, because a failed build leaves an INVALID index that `IF NOT EXISTS` skips on the retry. `Migrate` refuses to succeed while any index is invalid (see `00004_domain_reconcile_index.sql`).
- Never edit a migration that has been merged into `develop`.

## Queries (sqlc, `internal/core/store/postgres/queries`)

- Explicit column lists (no `SELECT *`), `LIMIT` on every `:many`, keyset pagination (`WHERE (created_at, id) < ($2, $3) ORDER BY created_at DESC, id DESC`).
- Parameters only; never build SQL strings. Dynamic filters are compiled from a validated AST to parameters.
- Map driver errors at the store boundary: unique violation `23505` → `model.ErrConflict`, no rows → `model.ErrNotFound`.

## Store drivers

- The `postgres` driver implements the ports in `internal/core/ports` and passes the same contract suite as the `memory` driver.
- Pool: `pgxpool` with `MaxConns` from config, `MaxConnLifetime` with jitter, statement timeout per role, `otelpgx` tracing. No query outside a context with a deadline.
- Integration tests (`//go:build integration`) use testcontainers PostgreSQL 18, run migrations, connect as the non-owner app role, and include the **cross-tenant test**: data written for org A is invisible and unmodifiable from org B, including through direct SQL without the tenant setting.

## Review checklist

- [ ] New tenant table: `org_id`, index, RLS enabled + forced + policy, in the same migration.
- [ ] Migration is expand/contract, has `lock_timeout`, passes squawk; `make generate` run.
- [ ] Store method in both drivers; contract suite and cross-tenant test updated.
