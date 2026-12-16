# ADR-026: Platform Admin Plane, Abuse Desk & Audited Staff Access

- **Status:** Accepted
- **Date:** 2026-12-04
- **Extends:** ADR-003, ADR-023

## Context

The design automated abuse detection (breakers, anomaly holds, probation), but nothing described how staff review a signup, handle an `abuse@` report, suspend a tenant, or look at a customer's data when supporting them. Without a defined path, these happen through direct database access, which breaks tenant isolation ([ADR-003](./ADR-003-multi-tenant-b2b-isolation-postgres-rls.md)) and leaves no audit trail.

## Decision

1. **Staff actions are Mail Core RPCs** in a separate `AdminService` (`proto/concord/core/v1/admin.proto`), callable only by the staff console's service identity. There is no direct database access for staff.
2. **A separate staff console** (its own origin, behind Zero Trust access with SSO and passkey MFA, never exposed on the customer console origin) served by `concord-api --role=admin`.
3. **Staff roles** (`support`, `abuse`, `sre`, `admin`) are stored in `platform_staff`. Platform-wide lists (tenants, cases, IP inventory) show metadata only.
4. **Tenant data needs a grant:** viewing a tenant's messages, contacts, or mailboxes requires a `staff_access_grants` row with a reason and ticket reference, read-only by default, expiring within 4 h. The core sets the tenant context from the grant, so RLS still applies. Every use is written to the tenant's `audit_logs` with `actor_type = staff`, and the tenant can see it.
5. **Abuse cases** are rows in `abuse_cases`, opened automatically by the policy engine and the `abuse@` ARF parser, and worked through the flow in [docs/COMPLIANCE.md §4](../COMPLIANCE.md#abuse-desk-workflow).
6. **Signups are approved manually until GA.** After GA, automatic verification approves low-risk signups and queues the rest.
7. **Break-glass** infrastructure access follows [docs/OPERATIONS.md §5](../OPERATIONS.md#5-access-break-glass--staff-actions).

## Alternatives Considered

- **Staff use the customer console with a super-admin flag:** one XSS or session bug away from cross-tenant access; rejected.
- **Direct SQL through a bastion:** no per-tenant audit, bypasses policy; rejected.
- **A third-party back-office tool with database credentials:** adds a sub-processor with full data access; rejected.

## Consequences

- **Positive:** tenant isolation holds for staff too; customers can see who accessed their data and why; abuse handling has a queue and targets.
- **Negative / Mitigations:** another console to build (kept small: tables and forms on the shared component library); grants add friction to support (4 h grants are quick to create and the ticket reference is mandatory by design).

## Verification

The isolation suite includes staff identities (no grant → denied; expired grant → denied; read-only grant → writes denied). An alert fires on any `AdminService` call that has no matching audit row. Access grants are reported quarterly.

## Addendum (2026-12-16): the staff console's menus, overrides and domain disputes

**Design, not built yet.** The staff console does not exist; this is the decision for its layout and for three duties it takes on.

**Menus.** The staff console has these menus:

| Menu | What it holds |
| :--- | :--- |
| Dashboard | Platform health and queue sizes. |
| Tenants | A per-organization view in which every catalog setting can be overridden ([ADR-032](./ADR-032-settings-catalog-defaults-and-layered-overrides.md)). It also holds suspend and resume, the plan, access grants and the credits view (below). |
| Signup review | The queue of signups that wait for approval (point 6). |
| Abuse cases | The `abuse_cases` queue ([COMPLIANCE.md §4](../COMPLIANCE.md#abuse-desk-workflow)). |
| Domains and disputes | Domain disputes (below). |
| IP pools and warmup | The IP inventory, pools and warmup state. |
| Plans and pricing | The plans of `plans.yaml` and their Stripe prices ([ADR-027 addendum](./ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-stripe-is-the-billing-provider)). |
| Platform defaults | The platform values of the settings catalog. |
| Staff and access grants | `platform_staff` and `staff_access_grants`. |
| Audit | The staff audit trail. |

"Super admin" means the staff `admin` role in this separate console. It is never a flag in the customer console, which keeps the rejection above.

**Menus by staff role.** A menu a role cannot use is hidden. Hiding is convenience: the Mail Core checks the staff role on every `AdminService` call.

| Role | Menus |
| :--- | :--- |
| `admin` | All |
| `sre` | Dashboard, IP pools and warmup, Platform defaults (read), Audit |
| `abuse` | Abuse cases, Signup review, Tenants (suspend only), Domains and disputes |
| `support` | Tenants (read), Staff and access grants (request a grant) |

**Overrides.** A staff override of a setting follows [ADR-032](./ADR-032-settings-catalog-defaults-and-layered-overrides.md) point 2: a reason, a ticket reference and an optional expiry are required, the override is audited, and the organization sees it in its audit log with `actor_type = staff`. The alert on an `AdminService` call without an audit row covers the override RPCs. An override cannot remove a hard rule (ADR-032 point 3).

**Credits.** The Tenants view has a Credits tab: the balance, the full history, a form to grant a gift credit (reason, ticket reference, optional expiry) and an action to reverse an entry. Only the `admin` role can grant or reverse; the other roles read ([ADR-027 addendum](./ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-credits-and-gift-credits)).

**Domain disputes.** A domain name is claimed by one organization at a time ([DNS.md, Domain claiming](../DNS.md#domain-claiming-design-not-built-yet)). When an organization says a verified domain belongs to it, the dispute goes to the Domains and disputes menu, where `abuse` and `admin` staff decide. Each side proves ownership with a fresh token the staff member issues, published at `_concord.<domain>`. The decision, the evidence reference and the ticket are audited in both organizations' audit logs. Operations: [OPERATIONS.md](../OPERATIONS.md#resolving-a-domain-dispute-design-not-built-yet).
