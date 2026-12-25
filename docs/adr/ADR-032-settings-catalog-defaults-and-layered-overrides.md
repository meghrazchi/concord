# ADR-032: Settings Catalog, Automatic Defaults & Layered Overrides

- **Status:** Accepted (partly built: the registry, layered resolution, the policy gates, `SettingsService` and the staff RPCs, REST, SDK, `concordctl` and the three tools; automatic provisioning on signup, domain add, plan change and mailbox create (`internal/core/provision`; no warmup schedule per domain, the Stripe customer is created by billing, not by provisioning; `security.mfa_required` recorded but not enforced); not built: the domain scope, credits, the consoles and the staff MCP server)
- **Date:** 2026-12-16
- **Deciders:** Concord core team
- **Extends:** ADR-013, ADR-026, ADR-027

## Context

Per-tenant behaviour is configured in several places today. Plan limits are in `internal/core/plan/plans.yaml` ([ADR-027](./ADR-027-usage-metering-and-billing-boundary.md)). Some defaults are `CONCORD_*` environment variables of the core. Some choices are columns on the organization (retention, tracking). None of them has one name, one type, one allowed range or one rule about who may change it, and none shows the organization where a value came from.

Support staff have no audited way to raise a limit for one customer. The organization console ([ADR-007](./ADR-007-web-ui-react19-vite-pwa-and-mjml.md)) and the staff console ([ADR-026](./ADR-026-platform-admin-plane-and-abuse-desk.md)) would each need hand-written pages for every setting. A new organization, domain or mailbox also gets its defaults from separate code paths, so what a new tenant starts with is hard to state and to test.

This ADR is the decision. Nothing in it is built yet.

## Decision

1. **One settings catalog in the Mail Core.** It is a registry in the style of the tool registry in `internal/tools`: each setting is registered once with its key (dotted, for example `sending.rate_limit_per_minute`), category, type, default, allowed range, scope (`platform`, `plan`, `organization` or `domain`), the staff roles and the organization roles that may change it, and whether the organization can see it. Nothing that shapes a tenant's behaviour is configured by hand or by an ad-hoc environment variable. Over time the existing scattered limits move into the catalog: per-tenant `CONCORD_*` defaults, the limits of `plans.yaml` and the organization's settings. Infrastructure configuration (addresses, timeouts, drivers, secrets) stays in the environment and in `deploy/`.
2. **Layered resolution of the effective value.** In this order, later layers win:
   1. the platform default (the catalog, with platform values set by staff);
   2. the plan's value;
   3. the organization's own choice, only within the plan's allowed range;
   4. a staff override, which may exceed the plan. It needs a reason and a ticket reference, may have an expiry, is audited, and is visible to the organization in its audit log with `actor_type = staff`.

   The API returns the effective value together with its source: `default`, `plan`, `organization` or `override`.
3. **Hard rules are not settings, not even for the staff `admin` role.** Every outbound message passes `internal/core/policy`. Unsubscribe handling, complaint and hard-bounce suppression, and tenant isolation (row-level security) cannot be turned off. Staff may change thresholds, but not remove gates.
4. **Defaults are applied automatically on events.** Provisioning is idempotent and tested:

   | Event | What is applied |
   | :--- | :--- |
   | Organization signup | Free plan with its quotas and rate limits, the creator as `owner`, MFA required, default retention, a Stripe customer ([ADR-027 addendum](./ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-stripe-is-the-billing-provider)) |
   | Domain added | Ownership token, DKIM keys, the DNS plan, a provider apply when a provider is connected, verification polling, the warmup schedule, a DMARC `p=none` suggestion, tracking off |
   | Plan change | Limits recomputed from the new plan; overrides are kept |
   | Mailbox created | Quota and retention from the plan |

5. **One access path.** Reads and writes go through Core RPCs: a `SettingsService` for organizations and override RPCs on `AdminService` for staff. The REST API, the SDK and the MCP tools sit on top of them ([API.md §6f](../API.md#6f-settings)). Consoles never touch the database.

6. **Every catalog setting is reachable from every surface.** The console, the REST API, the SDK, `concordctl` and MCP all go through the same `SettingsService`; none has a path of its own. Organization commands are `concordctl settings list|get|set|reset` and `concordctl credits balance|ledger`. Staff commands live under the existing `concordctl admin` group: `concordctl admin settings override|clear-override` and `concordctl admin credits grant|reverse|ledger`. A grant or reversal needs `--reason` and `--ticket`, and the Mail Core allows it only to the staff `admin` role. Organizations get the tools `settings.list`, `settings.get`, `settings.update` and `credits.get` ([MCP_AND_TOOLS.md](../MCP_AND_TOOLS.md#settings-and-credits-tools)). A catalog entry may mark a setting as sensitive (it loosens a limit or touches security); `settings.update` then needs the user's confirmation like the other confirmed tools. Staff writes (overrides, credit grants and reversals) are reachable from the staff console, `concordctl admin` and the staff MCP server ([ADR-026 addendum](./ADR-026-platform-admin-plane-and-abuse-desk.md#addendum-2026-12-16-staff-tools-over-mcp)); they are never on the customer MCP server.

## Alternatives Considered

- **Per-service environment variables (the status quo):** not per tenant and not auditable; rejected.
- **A generic key-value table without a typed registry:** no validation, no ranges and no permission per key; rejected.
- **A feature-flag SaaS:** it is a sub-processor and tenant data leaves the platform; rejected.

## Consequences

- **Positive:** one place states every tenant-facing default, range and permission. Consoles render settings from the catalog, so a new setting needs no UI work. Staff exceptions are audited and visible to the customer. What a new tenant starts with is testable.
- **Negative / Mitigations:** moving the existing limits is a long migration. Each setting moves on its own, and until it moves the old source stays the only source, never both. Resolution adds a read to the hot send path; the resolved values of an organization are cached per replica and invalidated like the plan today ([ADR-027](./ADR-027-usage-metering-and-billing-boundary.md)), so the send path keeps its single limiter round trip ([ADR-031](./ADR-031-fixed-window-rate-limits-one-script-per-gate.md)).

## Verification

Planned tests, which the build must add:

- Every registered setting has a default, a range and its permissions; a setting missing one fails the build.
- A table test of the resolution order: default, plan, organization within range, organization out of range (refused), override above the plan, override after its expiry.
- A test that no setting can disable a policy gate, and that the policy engine reads no gate switch from the catalog.
- Provisioning-on-event tests for signup, domain add, plan change and mailbox create, each run twice to prove they are idempotent.
- A parity test, in the style of the drift and isolation tests of `internal/tools`, that fails when a catalog setting, a write RPC of `AdminService` for settings or credits, or a credits read has no `concordctl` command (the command table of `internal/ctl`) or no tool in the registry (`internal/tools`, `tools.NewRegistry`), and when a staff write is missing from the console, `concordctl admin` or the staff MCP server, unless it carries a written reason for the exemption. The test reads the catalog and the generated service descriptors, so a new setting or RPC fails the build until it is wired.
- An `audit_logs` row for every change, including a staff override, and the existing alert on an `AdminService` call without an audit row ([ADR-026](./ADR-026-platform-admin-plane-and-abuse-desk.md)).
