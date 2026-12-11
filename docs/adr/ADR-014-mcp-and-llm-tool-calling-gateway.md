# ADR-014: Unified MCP & LLM Tool-Calling Gateway (`concord-mcp`)

- **Status:** Accepted
- **Date:** 2026-12-04
- **Extends:** ADR-009

## Context

Customers want to reach the Mail Core from AI agents in two ways:

1. **MCP clients** (Claude Desktop, Claude Code, IDE agents, custom agents) that speak the Model Context Protocol.
2. **Direct LLM tool calling**: their own backend passes Concord tool definitions to a model API (Anthropic Messages `tools`, OpenAI-compatible `functions`) and executes the calls the model returns.

Maintaining two hand-written tool catalogs would drift. Agent access is also the riskiest surface for spam abuse: an autonomous loop can send at machine speed.

## Decision

1. **One tool registry, two transports.** `internal/tools` defines each tool once: name, description, JSON Schema input and output generated from the proto messages, required scope, risk class, and a handler that calls `concord-core` over ConnectRPC. `concord-mcp` exposes it as:
   - **MCP** over **Streamable HTTP** (`https://mcp.concord.example/mcp`) and **stdio** (`concordctl mcp`), using the official Go SDK `github.com/modelcontextprotocol/go-sdk`.
   - **Tool-calling REST:** `GET /v1/tools?format=anthropic|openai|jsonschema` returns ready-to-paste tool definitions, and `POST /v1/tools/{name}:invoke` executes one call with the same auth, scopes, and audit trail.
2. **Authorization:** MCP HTTP uses **OAuth 2.1 with PKCE**, following the MCP authorization spec (Concord is the authorization server, with Protected Resource Metadata at `/.well-known/oauth-protected-resource`). Machine clients may use scoped `concord_mcp_*` keys. Tokens carry `org_id`, scopes, optional mailbox and domain bindings, and a per-token send budget.
   Core replicas cache a validated access token for 30 s. A revoked token or grant, an ended client and a suspended or deleted organization are evicted on every replica over the invalidation bus on its own subject (`core.oauth.invalidate`, message `{scope: grant|client|org, <id>}`), not by widening the credential message: a replica that predates it never subscribes to the new subject, so a rolling deploy cannot hand it a message it misreads, and a scope added later is dropped (and counted) by older replicas, which then fall back to the 30 s TTL. The cache is keyed by an HMAC of the token, and a replica without a live subscription serves entries cached less than 5 s ago only.
3. **Risk classes and guardrails:**
   - `read` tools (search, get thread, DNS check, deliverability health) run freely within scope.
   - `write` tools (create draft, upsert template) are idempotent and audited.
   - `send` tools (`send.transactional`) require the `send:tx` scope and a verified domain, are capped by a per-token hourly budget (default 100), and pass the full Mail Core policy pipeline.
   - **No bulk/marketing send tool exists.** Campaigns can only be drafted (`campaign:draft`) and must be confirmed by a human in the console.
4. **Prompt-injection hygiene:** Email bodies returned to agents are plain-text, length-capped, and wrapped in clearly delimited `untrusted_content` fields. Tools never follow instructions found in email content, and `send` tools ignore recipient addresses that are not given explicitly in the tool arguments.

## Alternatives Considered

- **MCP only:** Excludes teams that already have their own agent loop and only need tool schemas.
- **Hand-written MCP JSON:** Fast to start, but schemas drift from the core contract.
- **Community MCP Go libraries (`mark3labs/mcp-go`):** Viable fallback; the official SDK is preferred for spec-tracking and long-term support.

## Consequences

- **Positive:** One tool catalog serves every agent ecosystem, and the generated schemas are always in sync with the core. Agent traffic gets the same anti-spam enforcement as every other send path.
- **Negative / Mitigations:** The MCP spec still evolves quickly. The SDK version is pinned by Renovate, and MCP conformance tests run in CI (`internal/tools/conformance_test.go`) against a reference client.
