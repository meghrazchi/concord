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
# Then run /mcp in Claude Code: OAuth opens the console in the browser;
# sign in, choose the organization and the permissions to grant.
```

Without OAuth (or for CI), pass a key instead:

```bash
claude mcp add --transport http concord https://mcp.concord.example/mcp \
  --header "Authorization: Bearer concord_mcp_…"
```

### Any client (JSON config)

```json
{
  "mcpServers": {
    "concord": { "type": "http", "url": "https://mcp.concord.example/mcp" }
  }
}
```

A client that implements the MCP authorization spec (2025-06-18) needs nothing else: it discovers the authorization server from the `401`, registers itself and opens the consent page ([§6](#6-oauth-21-authorization-as-built)). Clients without OAuth support send `"headers": {"Authorization": "Bearer concord_mcp_…"}`.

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
| `emails.search` | `mail:search` | read | `query` (mail search language, [INBOX.md §7](./INBOX.md#7-search); empty lists the newest mail), `limit?` (1–50), `cursor?` | message summaries (mailbox, message and thread IDs, folder, sender, subject, time, flags, size; never bodies) with sender and subject as **untrusted_content**, `next_cursor`, `estimated_total`; searches the mailboxes the key may read in its organization, enforced by the Mail Core |
| `emails.get_thread` | `mail:read` | read | `thread_id`, `max_chars≤20000` | messages as **untrusted_content** text + attachment metadata |
| `emails.create_draft` | `mail:draft` | write | `mailbox`, `to[]`, `subject`, `text`, `in_reply_to?` | `draft_id` |
| `send.transactional` | `send:tx` | send | `from`, `to[]≤50`, `subject` + `text`/`html`, `tracking?` (click and open tracking for this message; `true` is refused with `TRACKING_NOT_READY` unless the domain turned tracking on), `idempotency_key` | `message_id`, `status` (templated sends with `template_slug` + `variables` are made through the REST API and the SDK) |
| `messages.get_status` | `send:read` | read | `message_id` | event timeline |
| `messages.lint` | `send:tx` | read | `from`, `to[]?`, `subject`, `text`/`html`, `headers?`, `stream?` | `score`, `verdict` (`pass`, `warn`, `reject`), thresholds, findings (`rule`, `weight`, `summary`, `fix`), Rspamd `spam` when enabled; nothing is sent ([DELIVERABILITY.md §3](./DELIVERABILITY.md#3-content-rules-policy-v2)) |
| `templates.validate` | `template:write` | read | `subject`, exactly one of `mjml` and `html`, `text?`, `variables?` | rendered `subject`, `html` and `text`, `required_variables`, `missing_variables` and the content `lint` (score, verdict, findings with fixes; warnings only). A template that does not compile or breaks a sandbox limit fails with `TEMPLATE_INVALID` and says why. Nothing is stored or sent ([API.md §7](./API.md#6c-templates)) |
| `domains.get_dns_plan` | `dns:read` | read | `domain` | required records, and `bimi_notice` when the BIMI record is withheld until DMARC is enforced |
| `domains.verify_dns` | `dns:read` | read | `domain` | per-record status + exact fix |
| `domains.apply_dns` | `dns:write` | write | `domain`, `dry_run` (default `true`), `confirm?` | per-record change (create, update, unchanged, conflict, skip); record values and previous zone values as **untrusted_content** (the merged SPF and an existing DMARC record are zone content), checks after a real apply. Writing (`dry_run: false`) needs the user's confirmation |
| `domains.get` | `dns:read` | read | `domain` | the domain with its settings: `status`, `dkim_mode` (`direct` or `delegated`), `tracking_enabled`, `tracking_certificate_ready`, `bimi_logo_url`, `bimi_certificate_url`, `created_at`, `verified_at` |
| `domains.update_settings` | `dns:write` | write | `domain`, `dkim_mode?` (`direct`, `delegated`), `tracking_enabled?`, `bimi_logo_url?`, `bimi_certificate_url?` (https URLs, an empty string removes one; stored and validated, never fetched, no confirmation needed because nothing is published), `confirm?` (at least one setting) | the domain with its settings and, after a DKIM mode switch, a `next_step`. A DKIM mode switch changes the DNS plan at once and can degrade the domain until the customer publishes the new records, so it always needs the user's confirmation; so does turning tracking on (`TRACKING_NOT_READY` until the `links.<domain>` CNAME and certificate are ready), turning it off needs none. Pausing is not exposed ([API.md](./API.md#4-domains)) |
| `domains.rotate_dkim` | `dns:write` | write | `domain`, `confirm?` | the domain's DKIM keys (selector, algorithm, status; never key material) and the DNS plan with the new pending records. Always needs the user's confirmation; `ALREADY_EXISTS` while a rotation is pending |
| `domains.dispute_open` | `dns:write` | write | `name`, `contact`, `confirm?` | the dispute (`id`, `name`, `status`) and the ownership record (a fresh token) to publish at `_concord.<name>` as evidence. Always needs the user's confirmation and a contact for staff, which the model must ask for and never invent. The answer is the same for any name, so the tool reveals nothing about who has it ([DNS.md](./DNS.md#domain-claiming-as-built)); `INVALID_ARGUMENT` for a name that is already the user's domain or at ten open disputes |
| `deliverability.health` | `analytics:read` | read | none | overall `status` (`healthy`, `warning`, `recovering`, `paused`, `held`), every circuit breaker with its state, cause, cool-down, review flag and the last 5 minutes' and 24 hours' delivery counts, this hour's volume against the anomaly limit, and the trip thresholds ([DELIVERABILITY.md §4.7](./DELIVERABILITY.md#47-circuit-breakers-and-the-volume-anomaly-detector)) |
| `deliverability.dmarc_summary` | `analytics:read` | read | `domain` (name or `dom_` ID), `days?` (1–400, default 30) | DMARC aggregate report totals (messages, aligned DKIM/SPF passes, DMARC passes and failures, dispositions), `pass_rate`, per-day totals and the top 20 source IPs with `platform_ip`; reporter names as **untrusted_content** ([DELIVERABILITY.md §4.8](./DELIVERABILITY.md#48-dmarc-and-tls-rpt-reports)) |
| `deliverability.tls_summary` | `analytics:read` | read | `domain`, `days?` (1–400, default 30) | SMTP TLS report totals, failures by policy type and result type, per-day sessions; reporter names as **untrusted_content** |
| `suppressions.check` | `suppression:read` | read | `email` | suppressed?, reason, since |
| `usage.get` | `usage:read` | read | `from?`, `to?` (`YYYY-MM-DD`, ≤ 366 days), `stream?` | metered counters per UTC day and stream, totals |
| `inbox.list_mailboxes` | `inbox:read` | read | `domain` (name or `dom_` ID), `limit?` (1–100), `cursor?` | the domain's mailboxes (address, quota, active, owner, provisioning `status` and `status_reason`), `next_cursor` |
| `inbox.list_aliases` | `inbox:read` | read | `domain`, `limit?`, `cursor?` | aliases with their targets; `catch_all` marks the `*` alias |
| `inbox.list_inbound_routes` | `inbox:read` | read | `domain`, `limit?`, `cursor?` | routes (pattern, webhook URL, `strip_replies`); never the signing secret |
| `inbox.create_mailbox` | `inbox:write` | write | `domain`, `local_part`, `quota_bytes?` (1 MiB–1 TiB, default 10 GiB), `idempotency_key?` | the new mailbox (`status` `provisioning`); `ALREADY_EXISTS` when the address is taken, `INVALID_ARGUMENT` when inbound mail is not enabled on the domain |
| `inbox.create_alias` | `inbox:write` | write | `domain`, `local_part` (`*` for the catch-all), `targets[]` (1–20 of the organization's mailboxes), `confirm?`, `idempotency_key?` | the new alias. A catch-all (`*`) needs the user's confirmation: it captures every unknown address of the domain |
| `contacts.upsert` | `contact:write` | write | `email`, `consent` (`source`, `time`, `ip?`), `provenance` (`known` or `unknown`), `attributes?`, `timezone?`, `idempotency_key?` | the contact and `created`. `known` subscribes a new contact, `unknown` leaves it `pending` until double opt-in; suppressed addresses are never subscribed. Agents cannot force a status |
| `contacts.get` | `contact:read` | read | `contact_id` | the contact; attributes as **untrusted_content** |
| `contacts.list` | `contact:read` | read | `status?`, `audience_id?`, `limit?`, `cursor?` | contacts, `next_cursor`; attributes as **untrusted_content** |
| `audiences.list` | `contact:read` | read | `limit?`, `cursor?` | static and segment audiences (segments with their filter); names as **untrusted_content** |
| `schedules.create` | `send:tx` | send | `domain`, `kind` (`one_off`, `cron`, `recipient_tz`), `run_at?`, `cron_expr?`, `local_run_at?`, `timezone?`, `from`, `recipients[]` (1–100), `zones?`, `subject`, `text?`/`html?` (or `template_slug` with `variables?`, instead of those three), `tags?`, `tracking?`, `idempotency_key`, `confirm?` | the schedule (never its content). Always needs the user's confirmation: it commits future mail, which passes the full policy pipeline and the sending budget when it is sent. A `template_slug` (published transactional template) with `variables` replaces subject, text and html; it is checked now and rendered at each run |
| `schedules.list` | `send:read` | read | `limit?`, `cursor?` | schedules with status, next run and last run outcome; never message content |
| `schedules.cancel` | `send:tx` | write | `schedule_id` | the canceled schedule; idempotent. Pause and resume stay on REST and the console |
| `campaigns.create_draft` | `campaign:draft` | write | `name`, `domain` (name or `dom_` ID), `audience_id`, `template_slug` (a published marketing template), `from`, `variables?`, `idempotency_key` | the draft campaign (`status` `draft`, name as **untrusted_content**). It sends nothing and no tool can schedule it: a person does that in the console or with a key holding `send:mkt` |
| `campaigns.get` | `campaign:read` | read | `campaign_id` | the campaign with status, `failure_reason` and `counts` (`total`, `sent`, `suppressed`, `skipped`); name as **untrusted_content** |
| `campaigns.list` | `campaign:read` | read | `limit?`, `cursor?` | campaigns, newest first, `next_cursor` |

Schemas are written by hand in `internal/tools/schemas` (to keep the agent-facing descriptions and bounds) and checked two ways in CI: as golden files (`internal/tools/testdata`), and against the proto request each tool feeds (`internal/tools/schema_drift_test.go`). The drift test fails on a renamed, removed or retyped proto field, a changed enum, a proto field no tool exposes and no one listed as handler-set, or a required argument that proto3 marks `optional`. A new tool must be added to its `toolRequests` table with its request message and a reason for every difference. Output schemas are reshaped summaries and are covered by the golden files and invoke tests.

The `inbox.*` tools resolve a domain name through the DNS service, which needs `dns:read`; a token with only the `inbox` scopes passes the `dom_` ID instead.

Inbound routes can be listed but not created or deleted by an agent. A route posts every matching message, with its full text and attachments, to any public HTTPS URL, so an agent that could create one (for example after reading a prompt-injected email) could forward a domain's mail to an attacker. Deleting a route silently stops delivery to the application that relies on it. Both stay with people: the REST API, the SDK and the console ([API.md §4](./API.md#inbound-routes)).

### Settings and credits tools

The three `settings.*` tools and `credits.get` are in the registry ([ADR-032](./adr/ADR-032-settings-catalog-defaults-and-layered-overrides.md) point 6, [API.md §6f](./API.md#6f-settings)). They are for organizations. Staff tools are a separate server ([below](#staff-tools-as-built)).

| Tool | Scope | Risk | Input (summary) | Output (summary) |
| :--- | :--- | :--- | :--- | :--- |
| `settings.list` | `settings:read` | read | `category?`, `limit?`, `cursor?` | the visible settings with `key`, `category`, effective `value`, `source` (`default`, `plan`, `organization` or `override`), `range` and `editable` |
| `settings.get` | `settings:read` | read | `key` | one setting, as above |
| `settings.update` | `settings:write` | write | `key`, `value` (text: a number, `true` or `false`, or a name or duration) or `reset` (`true` returns to the plan or default value), `confirm?` | the setting after the change. Every call needs the user's confirmation, because the sensitive settings loosen a limit |
| `credits.get` | `credits:read` | read | none | `balance`, `currency`, the soonest expiry and the latest ledger entries (amounts in the smallest currency unit) |
| `audit.list` | `audit:read` | read | `actor_type?`, `actor_id?`, `action?` (exact, or a prefix ending in a dot), `from?`, `to?` (RFC 3339), `limit?`, `cursor?` | the organization's audit events, newest first, and `next_cursor`. No tool exports or erases data: an agent is never given a way to take a whole organization's data out |

A refusal is `SETTING_OUT_OF_RANGE` or `SETTING_NOT_EDITABLE` ([API.md §6f](./API.md#6f-settings)). No tool on this server writes credits. A registry test will keep it so, like `TestNoToolCanSendACampaign`; `TestNoStaffSettingIsATool` already keeps overrides and platform values out of the registry.

### Staff tools (as built)

Staff tools run on a separate server, `concord-mcp --role=admin`, on the staff console's origin behind Zero Trust, never on the customer endpoint ([ADR-026 addendum](./adr/ADR-026-platform-admin-plane-and-abuse-desk.md#addendum-2026-12-16-staff-tools-over-mcp)). Sign-in is the staff member's SSO and passkey through OAuth 2.1 with short-lived tokens bound to their role. Every write needs the user's confirmation through MCP elicitation and is refused when the client cannot confirm. Every call is audited with `actor_type = staff`, the tool name and the MCP transport. Tenant content in output is `untrusted_content`; tenant data needs a `staff_access_grants` row. A tool changes one organization or one entry, never a batch. **As built (2026-12-16).** The server is `concord-mcp --role=admin` (`cmd/mcp/admin.go`) and the tools are the registry `tools.AdminCatalog` (`internal/tools/admin.go`), separate from the customer registry: the customer server lists no `admin.*` tool and the staff server no customer tool (`TestStaffRegistryInvariants`). Differences from the design above:

- **Authentication.** The staff member is identified on every request by the Zero Trust proxy's subject header plus its ingress secret and the staff roster (`CONCORD_ADMIN_ROSTER_FILE`); OAuth 2.1 tokens are not built. The role is re-read from the roster on every call. A tool's scope is the staff permission it needs (`admin:read`, `admin:credits.write`, ...), so `tools/list` shows a role only what it may call, and the handler checks the role again.
- **Writes.** Every write tool is `ElicitationOnly`: it runs only after the staff member accepts a form prompt that lists the tool and every argument, and a client that cannot elicit has the call refused (no `confirm` argument exists). The tool-calling REST transport is not mounted on this server.
- **Audit.** The core audits each `AdminService` call (the organization's log, the staff ID). The tool name and the MCP transport are in the server's per-call log line (tool, staff ID, argument hash, result) only, because the core has no RPC to record them.
- **Untrusted content.** The contact text of a domain dispute, written by a customer, is returned inside `untrusted_content`. Tenant data (messages, contacts, mailboxes) is not exposed: the core has no `staff_access_grants` yet.
- **Not tools.** `admin.org_get` (no `AdminService` RPC returns an organization), platform setting writes and the payment-method sync (not in the ADR write list) have no tool; the parity test records the reasons.

Tools: `admin.settings_get`, `admin.settings_override`, `admin.settings_clear_override`, `admin.credits_ledger`, `admin.credits_grant`, `admin.credits_reverse`, `admin.org_suspend`, `admin.org_resume`, `admin.org_restore`, `admin.org_set_plan`, `admin.domain_disputes_list` (added), `admin.domain_dispute_get` (added) and `admin.domain_dispute_resolve`. Their `reason` and `ticket` are required on every write. `TestEveryStaffWriteIsInTheConsoleTheCLIAndTheStaffMCPServerOrExempt` (`internal/staffapi/parity_test.go`) fails when an `AdminService` write is missing from the staff API, `concordctl` or the staff server without a written reason.

| Tool | Staff role | Risk | Input (summary) | Output (summary) |
| :--- | :--- | :--- | :--- | :--- |
| `admin.org_get` | any | read | `organization_id` | the organization's metadata, plan, status and credit balance |
| `admin.settings_get` | any | read | `organization_id`, `key?` | effective values with source, including overrides |
| `admin.settings_override` | `admin` | write, confirmed | `organization_id`, `key`, `value`, `reason`, `ticket`, `expires_at?` | the override |
| `admin.settings_clear_override` | `admin` | write, confirmed | `organization_id`, `key`, `reason`, `ticket` | the setting after the change |
| `admin.credits_ledger` | any | read | `organization_id`, `limit?`, `cursor?` | the ledger entries |
| `admin.credits_grant` | `admin` | write, confirmed | `organization_id`, `amount`, `reason`, `ticket`, `expires_at?`, `idempotency_key` | the new entry |
| `admin.credits_reverse` | `admin` | write, confirmed | `organization_id`, `entry_id`, `reason`, `ticket`, `idempotency_key` | the reversing entry |
| `admin.org_suspend`, `admin.org_resume`, `admin.org_restore` | `abuse` (suspend) or `admin` | write, confirmed | `organization_id`, `code?` (suspend), `reason`, `ticket` | the organization's status |
| `admin.org_set_plan` | `admin` | write, confirmed | `organization_id`, `plan`, `reason`, `ticket` | the plan |
| `admin.domain_dispute_resolve` | `abuse` or `admin` | write, confirmed | `dispute_id`, `decision`, `reason`, `ticket` | the decision |

## 4. Safety model

1. **Scopes and bindings:** a token carries `org_id`, scopes, and optional mailbox/domain bindings. Tools outside its scopes are hidden from `tools/list`. Tenant isolation is tested at the tool level: `internal/core/rpc/isolation_tools_test.go` calls every registered tool through MCP and `/v1/tools` as one organization naming another's IDs (both directions, real Mail Core stack) and fails on any success where a refusal is due, any of the other organization's data in any received byte (wrapped untrusted content included), and any state change; a new tool needs a case in `toolCases` or a reasoned exemption.
2. **Send budget:** each token (a `concord_mcp_` key, or one OAuth grant with all its access tokens) has an hourly cap on `send.transactional` recipients (default 100, configurable up to the org's quota). Exhaustion returns `QUOTA_EXCEEDED` with `retry_after`.
3. **No bulk send by agents:** marketing campaigns can only be drafted. There is no tool that schedules, pauses, resumes or cancels a campaign, and the core refuses those calls to a key without `send:mkt`; `TestNoToolCanSendACampaign` fails on a campaign tool beyond create_draft, get and list or on any tool holding `send:mkt` or `campaign:write`.
4. **Prompt-injection hygiene:** email content, and any text from external reports (DMARC and TLS-RPT reporter names), is returned as plain text inside an `untrusted_content` field, with a note telling the model not to follow instructions in it. Length is capped and HTML stripped. Send tools only accept explicit recipients from arguments, never "reply to whoever is in this email" style indirection: a registry-wide test (`internal/tools/send_recipients_test.go`) fails when a `send` tool has an argument that points at a message, thread, sender or contact, or a recipient argument that is not a bounded array of address strings, and `send.transactional` refuses `To`, `Cc` and `Bcc` in `headers`. An injection corpus test (`internal/tools/injection_corpus_test.go`: fake instructions, fake wrapper markers, HTML and scripts, bidi and zero-width characters, control bytes, oversized text) checks that hostile text stays a JSON string value of `untrusted_content`, is capped and has no markup or hidden characters.
5. **Same policy as every other path:** all sends pass the Mail Core gates in [DELIVERABILITY.md §2](./DELIVERABILITY.md#2-outbound-pre-send-policy-gates-blocking).
6. **Audit:** (checked end to end by `test/e2e`, [TESTING.md §5](./TESTING.md#5-end-to-end-scenarios-teste2e)) every tool call is written to `audit_logs` (`actor_type = mcp_token`, the key's ID or the OAuth grant's `ogr_` ID, tool, argument hash, result code) and is visible in the console.
7. **Elicitation:** for MCP clients that support it, `send.transactional` to more than 10 recipients, `domains.apply_dns` with `dry_run: false` and `inbox.create_alias` for the catch-all (`*`) and every `schedules.create` ask the user for confirmation before executing (other clients must pass `"confirm": true` after asking).

## 5. Errors

Tool errors are returned as `is_error: true` with a stable `reason` (`DOMAIN_NOT_VERIFIED`, `SUPPRESSED`, `QUOTA_EXCEEDED`, `SCOPE_REQUIRED`, …) and a human-readable `fix` the model can relay. Example:

```json
{"is_error": true, "reason": "DOMAIN_NOT_ALIGNED",
 "fix": "Sender 'news@acme.io' is not a verified domain for this organization. Verified domains: acme.com."}
```

## 6. OAuth 2.1 authorization (as built)

`concord-mcp` is an OAuth 2.1 protected resource and the console origin served by `concord-api` is its authorization server, as the [MCP authorization spec (2025-06-18)](https://modelcontextprotocol.io/specification/2025-06-18/basic/authorization) describes. All state (clients, codes, grants, tokens) lives in the Mail Core (`internal/core/oauth`, `OAuthService`); both adapters are stateless. `concord_mcp_` keys keep working on the same endpoint.

### Flow

```mermaid
sequenceDiagram
    participant C as MCP client
    participant M as concord-mcp (resource)
    participant A as concord-api (issuer, console origin)
    participant K as concord-core
    C->>M: POST /mcp (no token)
    M-->>C: 401 WWW-Authenticate: Bearer resource_metadata=".../.well-known/oauth-protected-resource/mcp"
    C->>M: GET RFC 9728 metadata → authorization_servers
    C->>A: GET /.well-known/oauth-authorization-server (RFC 8414)
    C->>A: POST /oauth/register (RFC 7591) → client_id (ocl_…)
    C->>A: browser: GET /oauth/authorize (PKCE S256, resource, state)
    A->>K: StartAuthorization (console session)
    A-->>C: consent page → user picks organization and permissions
    A->>K: Authorize → code (60 s, single use)
    A-->>C: 302 redirect_uri?code&state&iss
    C->>A: POST /oauth/token (code, code_verifier, resource)
    A->>K: ExchangeToken → access (1 h) + refresh token
    C->>M: POST /mcp Authorization: Bearer concord_oat_…
    M->>K: Authenticate (X-Concord-Resource: the /mcp URL)
```

### Endpoints

| Endpoint | Served by | Notes |
| :--- | :--- | :--- |
| `GET /.well-known/oauth-protected-resource/mcp` | concord-mcp | RFC 9728: `resource` (`<CONCORD_MCP_PUBLIC_URL>/mcp`) and `authorization_servers` (`CONCORD_MCP_AUTHORIZATION_SERVER`) |
| `GET /.well-known/oauth-authorization-server` | concord-api | RFC 8414. `issuer` is `CONCORD_CONSOLE_ORIGIN`; response type `code`, grant types `authorization_code` and `refresh_token`, PKCE `S256` only, client authentication `none`, `authorization_response_iss_parameter_supported` |
| `POST /oauth/register` | concord-api | RFC 7591, JSON. Public clients only (`token_endpoint_auth_method: none`). 1 to 10 redirect URIs; unknown metadata is ignored |
| `GET`, `POST /oauth/authorize` | concord-api | Consent page (needs a console session; without one, redirects to `/login?return_to=…`) and the user's decision |
| `POST /oauth/token` | concord-api | Form-encoded `authorization_code` (with `code_verifier`, `redirect_uri`, `resource`) and `refresh_token` grants |
| `POST /oauth/revoke` | concord-api | RFC 7009; an access or refresh token ends the whole grant; unknown tokens answer `200` |
| `GET /console/v1/oauth/grants`, `DELETE /console/v1/oauth/grants/{id}` | concord-api | The signed-in user's live grants (client, organization, scopes, last use) and revoking one |

Registration, token, revocation and metadata answer CORS with `Access-Control-Allow-Origin: *` (they never read cookies) and errors as RFC 6749 JSON (`{"error", "error_description"}`), not problem+json. The authorization pages send no CORS headers, cannot be framed and are `Cache-Control: no-store`. These endpoints are not part of the OpenAPI document: they follow the OAuth RFCs instead of the REST conventions.

### Rules

- **Clients:** public clients only (no client secrets). Redirect URIs are `https://…` or `http://` on a loopback address (`127.0.0.1`, `[::1]`, `localhost`); no fragments, wildcards, user info or encoded hosts. Matching is byte for byte, except that a loopback redirect matches on any port (RFC 8252 §7.3). Registration is limited to 20 per hour per client address; a client that obtained no token within 24 h of registering is purged, and one unused for 90 days is purged with its grants.
- **Authorization:** `response_type=code` with `code_challenge_method=S256` is required (`plain` is refused). `resource` (RFC 8707) is required on the authorization and code-exchange requests and must name a resource in `CONCORD_OAUTH_RESOURCES`. `state` (up to 1024 characters) is returned unchanged, with `iss` (RFC 9207). An invalid client or redirect URI is shown on the page and never redirected; every later error goes back to the client.
- **Consent:** the page names the client as untrusted text (its name is chosen by whoever registered it), shows the host the browser will return to (and says when it is the user's own computer), the resource, and one form per organization in which the user may grant something. The user unticks permissions they do not want. The form needs the console Origin and the session's CSRF token. 60 authorization requests per 15 minutes per user.
- **Scopes:** the scopes of the [tool catalog](#3-tool-catalog), exactly as `concord_mcp_` keys carry them. The user can grant only scopes their role has; marketing sends and management scopes (keys, members, webhooks) are never delegated. An empty `scope` requests every grantable scope and the user chooses. At each use, the grant's scopes are narrowed to the user's current role; a user who left the organization, or whose role no longer allows any granted scope, loses access at the next refresh or authentication.
- **Codes:** 256-bit, live 60 s, single use, bound to client, redirect URI, PKCE challenge, user, organization, scopes and resource. Replaying a code, or a failed exchange (wrong verifier, redirect URI or resource), revokes the grant and every token issued from it.
- **Access tokens:** opaque `concord_oat_` + 43 base64url characters, 1 h (`CONCORD_OAUTH_ACCESS_TTL`), bound to one resource: concord-mcp sends its resource URL with every authentication and the core refuses a token issued for another. Only the SHA-256 is stored.
- **Refresh tokens:** `concord_ort_…`, rotated on every use, 30 days (`CONCORD_OAUTH_REFRESH_TTL`), never past the grant (90 days, `CONCORD_OAUTH_GRANT_TTL`). A refresh may narrow scopes, never widen them. Presenting a rotated refresh token again revokes the grant and every token of it (reuse detection). Refresh and code tokens are never accepted as bearer tokens.
- **Limits:** the token endpoint allows 120 requests per minute per client and 300 per client address; revocation 120 per client address. Every recipient sent with a grant counts against that grant's hourly send budget (`MCPBudgetGate`, the same budget a `concord_mcp_` key has).
- **Revocation latency:** revoking (console, RFC 7009, reuse detection) takes effect at once in the core replica that handled it and, through the NATS invalidation bus (subject `core.oauth.invalidate`, opaque grant, client and organization IDs only), within milliseconds on the other core replicas; the same hooks evict the tokens of a suspended or deleted organization. If a message is lost the core replicas' 30 s cache TTL bounds it, and a replica that lost its subscription serves a cached token for 5 s at most ([runbook](./runbooks/credential-invalidation.md)). concord-mcp caches the principal it resolved for at most 30 s (`tools.AuthCacheTTL`), which the core cannot evict.
- **Audit:** registration is written to the identity trail; consent, issue, refresh, revocation, code and refresh reuse and failed exchanges to the organization's audit log (`oauth.*` actions); tool calls are audited under the grant ID. The metric `concord_oauth_events_total{event}` counts them without client or tenant labels.

### Configuration

| Service | Variable | Meaning |
| :--- | :--- | :--- |
| concord-core | `CONCORD_OAUTH_RESOURCES` | Comma-separated protected resources, for example `https://mcp.concord.example/mcp`. Set, the core serves `OAuthService` (requires `CONCORD_CONSOLE_TOKEN`) |
| concord-core | `CONCORD_OAUTH_ACCESS_TTL`, `_REFRESH_TTL`, `_GRANT_TTL` | Lifetimes (defaults `1h`, `720h`, `2160h`) |
| concord-api | `CONCORD_OAUTH_ENABLED` | `true` serves the endpoints above on the console origin (requires the console) |
| concord-mcp | `CONCORD_MCP_AUTHORIZATION_SERVER` | The issuer (the console origin). Set, `/mcp` accepts access tokens for `<CONCORD_MCP_PUBLIC_URL>/mcp` and names the issuer in its metadata; empty, keys only |

The local stack (`make dev`) enables all three: the issuer is `http://localhost:8080` and the resource `http://localhost:8081/mcp`.

Not built: client authentication (confidential clients), client ID metadata documents, `private_key_jwt`, DPoP or mTLS-bound tokens, and a consent page with the console's look. The tool-calling REST endpoints (`/v1/tools`) accept keys only.
