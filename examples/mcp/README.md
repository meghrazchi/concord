# Connect an AI agent over MCP

Create a key of kind `mcp` with only the scopes the agent needs (see [docs/MCP_AND_TOOLS.md](../../docs/MCP_AND_TOOLS.md)):

```sh
curl -X POST https://api.concord.example/v1/credentials \
  -H "Authorization: Bearer $CONCORD_API_KEY" -H "Idempotency-Key: $(uuidgen)" \
  -H "Content-Type: application/json" \
  -d '{"name":"claude-desktop","kind":"mcp","scopes":["send:tx","send:read","dns:read","suppression:read"]}'
```

The key is shown once. Keep it out of source control.

## Streamable HTTP (remote, preferred)

Point an MCP client that supports Streamable HTTP at `https://mcp.concord.example/mcp` and send `Authorization: Bearer <mcp key>`.

## stdio through `concordctl mcp` (local agents and CI)

`concordctl mcp` speaks MCP on stdin/stdout and forwards calls to the server named by `CONCORD_MCP_URL`, authenticating with `CONCORD_MCP_KEY`. [claude-desktop.json](./claude-desktop.json) is a ready Claude Desktop entry: merge it into `claude_desktop_config.json` and replace the key placeholder.

Agents only see the tools their key's scopes allow. A tool failure returns `is_error: true` with a stable `reason` and a `fix` sentence the agent can act on.
