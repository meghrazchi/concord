# ADR-001: Go 1.26+ as Primary Language & Stateless Service Topology

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

Concord requires a high-concurrency, low-memory backend capable of serving external B2B organizations across REST APIs, authoritative DNS verification, streaming malware-scan proxies, distributed cron/timezone schedulers, fair-share NATS workers, and a Model Context Protocol (MCP) server.

## Decision

Use **Go (Golang 1.26+)** as the single backend systems language across all Concord control-plane and worker binaries (`concord-core` Mail Core, plus the adapters `concord-api`, `concord-mcp`, `concord-smtp`, `concord-inbox`, `concord-dns`, `concord-scheduler`, `concord-worker`, and the `concordctl` CLI; see ADR-013), organized in one Go module with stateless horizontal processes.

## Alternatives Considered

- **Node.js / TypeScript:** Shares types with the React UI, but carries higher per-process memory overhead, weaker CPU-bound MIME/streaming throughput, and a less mature authoritative DNS library ecosystem than Go's `miekg/dns`.
- **Rust:** Maximum runtime performance (used by Stalwart, KumoMTA, and Meilisearch), but slower iteration velocity for B2B SaaS APIs, RBAC, billing/quotas, MJML orchestration, and MCP handlers.
- **Java / JVM:** Mature enterprise ecosystem, but heavy baseline memory footprint violates Concord's lightweight operational goal.

## Consequences

- **Positive:** Single static binaries (~20–50 MB RAM idle), first-class `miekg/dns`, `pgx/v5`, `crypto`, and goroutine streaming pipelines; trivial horizontal scaling behind Cloudflare / L4 load balancers.
- **Negative / Mitigations:** MJML does not have a canonical pure-Go compiler; mitigated by invoking either `mjml-rust` (`mrml` CLI/FFI) or a lightweight sidecar/WASM compiler cached by template version hash.
