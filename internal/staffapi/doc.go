// Package staffapi is the JSON backend of the staff console (ADR-026):
// "concord-api --role=admin". It is an adapter over the Mail Core's
// AdminService, the only caller of it with the staff console's service
// identity besides the staff MCP server, and holds no tenant state.
//
// Every request passes four gates, in order, and fails closed at each:
//
//  1. Identity: the Zero Trust proxy's subject header plus its ingress secret
//     must name a member of the roster (internal/staff).
//  2. Session: a signed, short-lived cookie issued to that same member.
//  3. CSRF: unsafe methods need the session's CSRF token in X-Concord-CSRF
//     and the console origin in Origin.
//  4. Role: the permission of the operation is checked against the role the
//     roster gives the member now (internal/staff.Admin); the Mail Core
//     validates and audits the call again.
//
// Every write needs a reason and a ticket. No endpoint returns tenant
// message, contact or mailbox data: that needs a staff_access_grants row that
// the Mail Core does not implement yet, so it is not exposed.
package staffapi
