package mcpserver

import (
	"context"
	"errors"
	"net/http"

	"github.com/meghrazchi/concord/internal/staff"
	"github.com/meghrazchi/concord/internal/tools"
)

// staffBearerPlaceholder stands in for a bearer token on staff calls: the
// staff server has no stored keys and no token to forward, because staff
// tools call the core through staff.Admin with the service identity.
const staffBearerPlaceholder = "zero-trust"

// StaffIdentifier identifies the staff member behind an MCP request from the
// Zero Trust proxy's assertion (internal/staff.Identity), on every request:
// the role is read from the roster each time, so a removed or demoted member
// loses access at their next call. An identity that is not on the roster is
// refused (ErrForbidden), a missing or unproven one is unauthenticated.
type StaffIdentifier struct {
	identity *staff.Identity
}

// NewStaffIdentifier returns the identifier of the staff MCP server.
func NewStaffIdentifier(identity *staff.Identity) StaffIdentifier {
	return StaffIdentifier{identity: identity}
}

// Identify implements Identifier.
func (i StaffIdentifier) Identify(_ context.Context, header http.Header) (tools.Principal, string, error) {
	member, err := i.identity.Authenticate(header)
	switch {
	case err == nil:
		return tools.StaffPrincipal(member), staffBearerPlaceholder, nil
	case errors.Is(err, staff.ErrNotStaff):
		return tools.Principal{}, "", ErrForbidden
	default:
		return tools.Principal{}, "", tools.ErrUnauthenticated
	}
}
