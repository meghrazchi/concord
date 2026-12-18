// Package staff is the platform staff surface shared by the two adapters that
// call the Mail Core's AdminService: the staff console backend
// (concord-api --role=admin, internal/staffapi) and the staff MCP server
// (concord-mcp --role=admin, internal/tools admin tools) (ADR-026).
//
// It holds what both must agree on: the staff roles and the permission each
// operation needs, the roster that maps a Zero Trust identity to a role, the
// operations themselves (validation, permission check, one AdminService
// call), and the signed staff session. The Mail Core stays the owner of all
// state; nothing here persists anything.
//
// Authorization fails closed: an unknown subject, an unknown role, an unknown
// permission and a missing role all deny. The role is re-read from the roster
// on every request, never from a token or a cookie.
package staff
