# MCP & LLM Tool Calling Guide

> Decisions: [ADR-009](./adr/ADR-009-native-mcp-server-and-deferred-self-hosted-ai.md) · [ADR-014](./adr/ADR-014-mcp-and-llm-tool-calling-gateway.md)

Concord exposes the Mail Core to AI agents through **one tool registry** and two transports:

| Transport | Endpoint | Auth | Best for |
| :--- | :--- | :--- | :--- |
| **MCP (Streamable HTTP)** | `https://mcp.concord.example/mcp` | OAuth 2.1 + PKCE, or `Authorization: Bearer concord_mcp_…` | Claude Desktop/Code, IDE agents, any MCP client |
| **MCP (stdio)** | `concordctl mcp` | `CONCORD_MCP_KEY` env var | Local agents and CI |
| **Tool-calling REST** | `GET /v1/tools`, `POST /v1/tools/{name}:invoke` | API key with tool scopes | Your own agent loop on any LLM API |

```mermaid
flowchart LR
    A["MCP client"] -->|"JSON-RPC over Streamable HTTP"| M["concord-mcp"]
    B["Your backend + LLM API"] -->|"GET /v1/tools → tools[]<br/>POST /v1/tools/x:invoke"| M
    M --> R["internal/tools registry<br/>schema · scope · risk · budget"]
    R -->|"ConnectRPC mTLS"| C["concord-core"]
    R --> AUD[("audit_logs")]
```

## 1. Connect an MCP client

### Claude Code

```bash
claude mcp add --transport http concord https://mcp.concord.example/mcp
# OAuth opens in the browser; choose the org and scopes to grant.
```

### Any client (JSON config)

```json
{
  "mcpServers": {
    "concord": { "type": "http", "url": "https://mcp.concord.example/mcp" }
  }
}
```

### stdio (CI / local)

```json
{
  "mcpServers": {
    "concord": { "command": "concordctl", "args": ["mcp"], "env": { "CONCORD_MCP_KEY": "concord_mcp_…" } }
  }
}
```

## 2. Use tools from your own agent loop

```bash
curl -s https://api.concord.example/v1/tools?format=anthropic \
  -H "Authorization: Bearer $CONCORD_API_KEY" > tools.json
```

Pass `tools.json` as the `tools` array to your model call. When the model returns a `tool_use` block, run it:

```bash
curl -s -X POST https://api.concord.example/v1/tools/domains.verify_dns:invoke \
  -H "Authorization: Bearer $CONCORD_API_KEY" -H "Content-Type: application/json" \
  -d '{"input":{"domain":"acme.com"}}'
```

The response is `{"content": …, "is_error": false}`. Return it to the model as the `tool_result`. `format=openai` returns OpenAI-compatible `functions`, and `format=jsonschema` returns raw schemas.

## 3. Tool catalog

| Tool | Scope | Risk | Input (summary) | Output (summary) |
| :--- | :--- | :--- | :--- | :--- |
| `emails.search` | `mail:search` | read | `query` (AST syntax), `mailbox?`, `limit≤50` | message summaries |
| `emails.get_thread` | `mail:read` | read | `thread_id`, `max_chars≤20000` | messages as **untrusted_content** text + attachment metadata |
| `emails.create_draft` | `mail:draft` | write | `mailbox`, `to[]`, `subject`, `text`, `in_reply_to?` | `draft_id` |
| `send.transactional` | `send:tx` | send | `from`, `to[]≤50`, `template_slug` + `variables` **or** `subject` + `text`/`html`, `idempotency_key` | `message_id`, `status` |
| `messages.get_status` | `send:read` | read | `message_id` | event timeline |
| `templates.validate` | `template:write` | write | `mjml`/`html`, `subject`, `sample_variables` | rendered HTML, lint warnings, spam score |
| `domains.get_dns_plan` | `dns:read` | read | `domain` | required records |
| `domains.verify_dns` | `dns:read` | read | `domain` | per-record status + exact fix |
| `domains.apply_dns` | `dns:write` | write | `domain`, `dry_run` (default `true`), `confirm?` | per-record change (create, update, unchanged, conflict, skip); record values and previous zone values as **untrusted_content** (the merged SPF and an existing DMARC record are zone content), checks after a real apply. Writing (`dry_run: false`) needs the user's confirmation |
| `domains.rotate_dkim` | `dns:write` | write | `domain`, `confirm?` | the domain's DKIM keys (selector, algorithm, status; never key material) and the DNS plan with the new pending records. Always needs the user's confirmation; `ALREADY_EXISTS` while a rotation is pending |
| `deliverability.health` | `analytics:read` | read | none | overall `status` (`healthy`, `warning`, `recovering`, `paused`, `held`), every circuit breaker with its state, cause, cool-down, review flag and the last 5 minutes' and 24 hours' delivery counts, this hour's volume against the anomaly limit, and the trip thresholds ([DELIVERABILITY.md §4.7](./DELIVERABILITY.md#47-circuit-breakers-and-the-volume-anomaly-detector)) |
| `suppressions.check` | `suppression:read` | read | `email` | suppressed?, reason, since |
| `usage.get` | `usage:read` | read | `from?`, `to?` (`YYYY-MM-DD`, ≤ 366 days), `stream?` | metered counters per UTC day and stream, totals |
| `campaigns.create_draft` | `campaign:draft` | write | `name`, `template_slug`, `audience_id` | `campaign_id` (requires human approval in console to send) |

Schemas are generated from `proto/concord/core/v1` and checked as golden files in CI.

## 4. Safety model

1. **Scopes and bindings:** a token carries `org_id`, scopes, and optional mailbox/domain bindings. Tools outside its scopes are hidden from `tools/list`.
2. **Send budget:** each token has an hourly cap on `send.transactional` recipients (default 100, configurable up to the org's quota). Exhaustion returns `RATE_LIMITED` with `retry_after`.
3. **No bulk send by agents:** marketing campaigns can only be drafted.
4. **Prompt-injection hygiene:** email content is returned as plain text inside an `untrusted_content` field, with a note telling the model not to follow instructions in it. Length is capped and HTML stripped. Send tools only accept explicit recipients from arguments, never "reply to whoever is in this email" style indirection.
5. **Same policy as every other path:** all sends pass the Mail Core gates in [DELIVERABILITY.md §2](./DELIVERABILITY.md#2-outbound-pre-send-policy-gates-blocking).
6. **Audit:** every tool call is written to `audit_logs` (`actor_type = mcp_token`, tool, argument hash, result code) and is visible in the console.
7. **Elicitation:** for MCP clients that support it, `send.transactional` to more than 10 recipients and `domains.apply_dns` with `dry_run: false` ask the user for confirmation before executing (other clients must pass `"confirm": true` after asking).

## 5. Errors

Tool errors are returned as `is_error: true` with a stable `reason` (`DOMAIN_NOT_VERIFIED`, `SUPPRESSED`, `RATE_LIMITED`, `SCOPE_REQUIRED`, …) and a human-readable `fix` the model can relay. Example:

```json
{"is_error": true, "reason": "DOMAIN_NOT_ALIGNED",
 "fix": "Sender 'news@acme.io' is not a verified domain for this organization. Verified domains: acme.com."}
```
