// Package tools is the single registry of Concord's AI-agent tools (ADR-014,
// docs/MCP_AND_TOOLS.md). Every tool is defined once here: name, description,
// JSON Schema input and output (draft 2020-12, golden-tested in three export
// formats), required scope, risk class and a handler that calls the Mail Core
// through the generated ConnectRPC clients with the caller's bearer forwarded.
//
// Transports only adapt: internal/tools/mcpserver serves the registry over MCP
// (Streamable HTTP), internal/tools/toolsrest serves GET /v1/tools and
// POST /v1/tools/{name}:invoke, and concordctl mcp bridges stdio to the remote
// MCP server. None of them contains tool logic: they authenticate the caller
// (Authenticator), then hand the call to an Invoker, which enforces, in order,
// scope (default deny), schema validation, recipient confirmation for large
// sends, a mandatory pre-send audit record, the handler with a deadline, error
// mapping to a stable reason code with a fix sentence, and the audit record of
// the result. The Mail Core remains the only authority for tenant, scope,
// policy and the per-token send budget: the checks here are defense in depth
// and UX (hiding tools the caller cannot use).
//
// Schemas are written by hand in schemas/ and checked against the proto
// request each tool feeds by schema_drift_test.go (approach chosen over
// generating them from the proto descriptors: generation would lose the
// agent-facing descriptions, bounds and the flattened, renamed arguments the
// tools expose, while a drift test keeps them and still fails on a renamed or
// retyped proto field, a changed enum, a new proto field nobody exposed, or
// a required argument that proto3 marks optional). Every tool must be listed
// there with its request message; each argument or field that differs is
// listed with a reason. Output schemas are reshaped summaries rather than
// proto responses and are covered by the golden files and invoke tests.
//
// Tools available (backed by existing RPCs): send.transactional,
// messages.get_status, messages.lint, domains.get, domains.update_settings,
// domains.get_dns_plan, domains.verify_dns, domains.apply_dns,
// domains.rotate_dkim, domains.dispute_open, suppressions.check, usage.get, deliverability.health,
// templates.validate, contacts.upsert, contacts.get, contacts.list,
// audiences.list, schedules.create, schedules.list, schedules.cancel,
// campaigns.create_draft, campaigns.get and campaigns.list (no tool schedules
// or sends a campaign), settings.list, settings.get and settings.update
// (the organization's own settings; staff overrides are not tools).
// The rest of the documented catalog (emails.get_thread, emails.create_draft)
// is planned and not registered
// until the Mail Core exposes the RPCs behind them (Planned).
package tools
