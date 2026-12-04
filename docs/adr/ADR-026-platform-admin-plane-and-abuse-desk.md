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
