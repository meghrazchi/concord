# ADR-013: Separated Mail Core Service & API-First Contracts (ConnectRPC + Buf)

- **Status:** Accepted
- **Date:** 2026-12-04
- **Supersedes:** the `concord-ingest` intake service described in early drafts (now a module inside `concord-core`)

## Context

Concord exposes mail capabilities through many front doors: the public REST API, the web console, SMTP submission, MCP (AI agents), LLM tool calling, the scheduler, and inbound processing. If every front door talks to PostgreSQL, NATS, and Valkey directly, business rules (domain ownership, suppression, quotas, trust tiers, circuit breakers) get duplicated and drift. One edge service that forgets the suppression check means spam, and spam means blocklisted IPs.

## Decision

1. Introduce **`concord-core` (the Mail Core)**: the **only** service that owns tenant business state and enforces send policy. It is the sole holder of read/write PostgreSQL credentials for tenant tables, the sole publisher to `CONCORD_TX`/`CONCORD_MKT`, and the sole authority for domain, credential, template, suppression, and message lifecycle.
2. Every other service is an **adapter**: `concord-api` (REST/console), `concord-mcp` (MCP + tool calling), `concord-smtp` (SMTP submission), `concord-inbox` (mailbox + inbound), `concord-dns`, `concord-scheduler`, and `concord-worker`. Adapters hold **no tenant DB credentials**. They call the core over a versioned internal API.
3. Define every contract in **Protocol Buffers** under `proto/concord/core/v1`, served with **ConnectRPC** (`connectrpc.com/connect`). One handler speaks gRPC, gRPC-Web, and Connect HTTP/JSON over plain `net/http`.
4. Manage contracts with **Buf**: `buf lint`, `buf format`, and `buf breaking --against main` run in CI. Generated Go stubs, the OpenAPI spec (`protoc-gen-connect-openapi`), and the MCP/tool JSON Schemas all come from the same `.proto` sources.
5. Enforce the boundary in code with **`depguard`** rules in `.golangci.yml`: packages under `internal/core/...` may only be imported by `cmd/core`. Adapters may import only `gen/concord/core/v1/...connect` clients and shared `internal/platform/...` libraries.

## Alternatives Considered

- **Shared library instead of a service:** No network hop, but every adapter would still need DB credentials, and policy changes would require redeploying every binary in lockstep.
- **Plain REST/JSON + hand-written OpenAPI:** Familiar, but nothing enforces breaking-change rules and schemas drift from the code.
- **gRPC (`google.golang.org/grpc`) only:** Mature, but needs a separate gateway for browsers and curl, and brings a heavier dependency tree than Connect.

## Consequences

- **Positive:** One place to audit spam, abuse, and tenancy rules. Adapters stay tiny and stateless and can be scaled, rewritten, or removed independently. The same contract feeds REST, MCP, and LLM tool schemas. Breaking API changes are caught before merge.
- **Negative / Mitigations:** One extra in-cluster hop (~0.3–1 ms) on the send path, mitigated by HTTP/2 keep-alive, L1 caches inside the core, and co-scheduling. The core is a critical dependency, mitigated by running ≥3 replicas across zones, a PodDisruptionBudget, and the HA patterns in ADR-010.
