# Runbook: MCP and Tool Calling Degraded

**Severity:** P2 · **Alerts:** `ConcordMCPToolAvailabilityBurn`, `ConcordProbeMCPFailing`

Tool surface: [MCP_AND_TOOLS.md](../MCP_AND_TOOLS.md).

## Symptoms

- `concord_tools_calls_total{reason=~"INTERNAL|UNAVAILABLE"}` rising for MCP (`transport="mcp.tool_call"`) or REST (`rest.tool_invoke`).
- The synthetic probe of `https://mcp.concord.example/.well-known/oauth-protected-resource` fails.
- Agents report tool errors or cannot connect.

## Impact

Agents cannot read or send through Concord. Sends through the API and SMTP are unaffected unless the core is the cause.

## Immediate mitigation

1. Probe failing: check the `concord-mcp` pods ([service-down.md](./service-down.md)) and the edge certificate.
2. `UNAVAILABLE` across all tools: the core is the cause; follow [core-degraded.md](./core-degraded.md).
3. Errors on one tool only, after a deploy: roll back.

## Diagnosis

1. Split by `tool` and `reason` (dashboard "Concord / MCP and tools"). User errors (invalid arguments, scopes, policy refusals) do not count against the SLO.
2. `pre-send audit failed, call refused`: the audit write failed and send tools fail closed; check the core and the database.
3. `concord_tools_call_duration_seconds` for timeouts.

## Fix

| Finding | Action |
| :--- | :--- |
| Core or database unavailable | Restore them |
| One tool broken | Roll back, fix forward with a test |
| Audit failures | Fix the audit store; never disable the pre-send audit |

## Verification

- Server-side reasons stay flat for 30 minutes; the burn alert resolves.
- The MCP probe and `tools/list` from the canary pass.
