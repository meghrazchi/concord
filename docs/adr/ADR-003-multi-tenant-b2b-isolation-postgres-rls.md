# ADR-003: Multi-Business B2B Isolation with PostgreSQL 18 Row-Level Security (RLS)

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

Because Concord serves external businesses (`organizations`), cross-tenant data leakage of emails, credentials, templates, or suppression lists is an existential security risk. Relying solely on developers remembering `WHERE org_id = $1` in every SQL query is brittle.

## Decision

Use a shared **PostgreSQL 18** cluster with **mandatory Row-Level Security (`ENABLE` + `FORCE ROW LEVEL SECURITY`)** on all tenant-owned tables, enforced via a single Go transaction wrapper (`db.WithTenantTx`) executing `SET LOCAL app.current_org_id = '<uuid>'`.

## Alternatives Considered

- **Database-per-Tenant / Schema-per-Tenant:** Strong isolation, but causes operational migration sprawl and connection-pool exhaustion past hundreds of B2B organizations.
- **Application-Level Filtering Only:** Fast to write initially, but one missing `WHERE` predicate in a join or search endpoint causes a cross-tenant breach.

## Consequences

- **Positive:** Defense-in-depth enforced by the PostgreSQL engine; transaction-scoped `SET LOCAL` guarantees zero tenant context bleed when connections return to `pgxpool`; seamless upgrade path to dedicated enterprise shards if an anchor tenant ever requires physical DB separation.
- **Negative / Mitigations:** Background cross-tenant workers (e.g., global scheduler or DNS poller) must explicitly assume a tightly scoped internal role (`concord_system_worker`) audited in code reviews.

## Addendum (2026-12-11): cross-tenant work uses SECURITY DEFINER functions, not a worker role

The decision above names a role `concord_system_worker` for background cross-tenant work. It was not built. Cross-tenant jobs (the DNS drift loop, the outbox and ledger claims, the usage aggregator, the organization purge) instead call `SECURITY DEFINER` functions owned by `NOLOGIN` roles: `concord_platform` (platform and claim functions) and `concord_org_purger` (organization purge, migration `00027`). `concord_app` stays tenant-only under row-level security and has no direct grant on the platform tables; each function does one named job, and the reviewed migration is the audit point. No login role can assume them.
