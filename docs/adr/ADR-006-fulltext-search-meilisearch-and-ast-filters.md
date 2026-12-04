# ADR-006: Full-Text Search with Meilisearch, Validated Filter AST & Stalwart Tantivy

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

Users, B2B developers, and MCP agents require sub-50ms full-text email search combined with rich structured filters (`from:`, `to:`, `has:attachment`, `type:`, `after:/before:`, `size:`, `is:unread`, `tag:`) without running a heavy multi-gigabyte JVM cluster, while desktop/mobile IMAP clients still expect standard `IMAP SEARCH`.

## Decision

Use a complementary dual-Rust search architecture:

1. **Meilisearch** as the primary application, B2B Console, Webmail, and MCP search index—enforcing tenant boundaries via HMAC **Meilisearch Tenant Tokens** (`org_id`) and compiling user queries through a strict **Go Validated Filter AST Parser** (`internal/search`).
2. **Stalwart Embedded Tantivy** inside mailbox shards to serve protocol-native `IMAP4 SEARCH` and `JMAP` queries with zero external hops.

## Alternatives Considered

- **OpenSearch / Elasticsearch:** Powerful at massive log scale, but carries heavy JVM memory (~2–4 GB+ minimum) and operational tuning overhead.
- **PostgreSQL `tsvector` Only:** Degrades under multi-million-row fuzzy/prefix full-text + multi-attribute facet combinations and increases primary DB CPU load.

## Consequences

- **Positive:** Sub-50ms typo-tolerant search in a tiny Rust binary; invalid filter syntax is caught deterministically by the Go AST parser with clear validation errors; Meilisearch natively supports hybrid vector search when Phase 6 self-hosted AI is enabled.
- **Negative / Mitigations:** Slight storage duplication of plain-text tokens between Stalwart Tantivy (for IMAP) and Meilisearch (for Web/API/MCP); mitigated by truncating indexed `text_body` in Meilisearch to the first `64 KB` of clean text per message.
