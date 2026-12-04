# ADR-009: Native Go MCP Server Now & Deferred On-Premise Self-Hosted AI

- **Status:** Accepted
- **Date:** 2026-12-04
- **Extended by:** ADR-014 (single tool registry serving MCP and LLM tool calling; OAuth 2.1; send budgets)

## Context

Modern B2B customers want AI agents and developer tools to interact safely with their email infrastructure (searching threads, checking DNS, drafting replies, triggering transactional templates), while strict enterprise privacy prohibits forwarding sensitive business emails to third-party cloud LLM providers.

## Decision

1. **Build `concord-mcp` in Core Platform (Phase 4):** Ship a native Go **Model Context Protocol (MCP)** server supporting **Streamable HTTP** (`https://mcp.concord.example/mcp`) and **Stdio**, secured by granular scoped `concord_mcp_*` credentials (`mail:search`, `mail:read`, `mail:draft`, `send:tx`, `dns:read`, `analytics:read`), Valkey rate limits, and immutable `audit_logs`.
2. **Defer Built-In AI Inference to Phase 6 (100% Self-Hosted Only):** Define clean, disabled-by-default Go interfaces in `internal/ai` (`TextGenerator`, `Embedder`, `SpamClassifier`) designed exclusively for **on-premise self-hosted vLLM / Ollama** clusters + Meilisearch hybrid vector search in Phase 6—never routing customer email bodies to external SaaS LLM APIs.

## Alternatives Considered

- **Cloud LLM APIs from Day 1:** Faster to prototype, but violates Concord's strict B2B email privacy guarantee and introduces recurring per-token third-party costs.
- **Deferring Both MCP and AI:** Misses immediate developer & automation value; an MCP server requires zero GPUs and works immediately with each customer's own authorized MCP client.

## Consequences

- **Positive:** Zero GPU cost during Phases 1–5; immediate agentic extensibility via MCP with strict RBAC guardrails; zero code refactoring needed when self-hosted vLLM/Ollama nodes are attached in Phase 6.
- **Negative / Mitigations:** Autonomous marketing blasts via MCP could pose abuse risks; mitigated by explicitly excluding bulk campaign execution from MCP scopes (allowing only `campaign:draft` and requiring human UI confirmation or dedicated CI workflow keys).
