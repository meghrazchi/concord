package staff

import "slices"

// Role is a platform staff role (ADR-026 point 3).
type Role string

// Staff roles.
const (
	RoleSupport Role = "support"
	RoleAbuse   Role = "abuse"
	RoleSRE     Role = "sre"
	RoleAdmin   Role = "admin"
)

// Valid reports whether r is a known role.
func (r Role) Valid() bool { return slices.Contains(allRoles, r) }

var allRoles = []Role{RoleSupport, RoleAbuse, RoleSRE, RoleAdmin}

// Permission is what one AdminService operation needs. The values double as
// the scopes of the staff MCP principal, so tools/list hides what a role
// cannot call.
type Permission string

// Permissions.
const (
	// PermRead reads organizations' settings and credit ledgers (any role).
	PermRead Permission = "admin:read"
	// PermSettingsWrite sets and clears a setting override of one organization.
	PermSettingsWrite Permission = "admin:settings.write"
	// PermPlatformSettingsWrite sets a platform value of the settings catalog.
	PermPlatformSettingsWrite Permission = "admin:platform_settings.write"
	// PermOrgSuspend suspends an organization.
	PermOrgSuspend Permission = "admin:org.suspend"
	// PermOrgLifecycle resumes and restores an organization.
	PermOrgLifecycle Permission = "admin:org.lifecycle"
	// PermOrgPlan assigns a plan.
	PermOrgPlan Permission = "admin:org.plan"
	// PermDisputesRead lists and reads domain disputes.
	PermDisputesRead Permission = "admin:disputes.read"
	// PermDisputesResolve decides a domain dispute.
	PermDisputesResolve Permission = "admin:disputes.resolve"
	// PermCreditsWrite grants and reverses credits.
	PermCreditsWrite Permission = "admin:credits.write"
	// PermBillingSync syncs the billing provider's payment methods.
	PermBillingSync Permission = "admin:billing.sync"
	// PermAuditRead reads the audit log of every organization.
	PermAuditRead Permission = "admin:audit.read"
)

// rolePermissions is the whole authorization matrix (ADR-026 menus by staff
// role). A role absent here has no permission.
var rolePermissions = map[Role][]Permission{
	RoleSupport: {PermRead},
	RoleSRE:     {PermRead, PermAuditRead},
	RoleAbuse:   {PermRead, PermOrgSuspend, PermDisputesRead, PermDisputesResolve},
	RoleAdmin: {
		PermRead, PermSettingsWrite, PermPlatformSettingsWrite, PermOrgSuspend, PermOrgLifecycle,
		PermOrgPlan, PermDisputesRead, PermDisputesResolve, PermCreditsWrite, PermBillingSync, PermAuditRead,
	},
}

// AllPermissions lists every permission, sorted.
func AllPermissions() []Permission {
	all := slices.Clone(rolePermissions[RoleAdmin])
	slices.Sort(all)
	return all
}

// PermissionsOf returns the permissions of role (none for an unknown role).
func PermissionsOf(role Role) []Permission {
	return slices.Clone(rolePermissions[role])
}

// Actor is the staff member behind a call: the roster ID (never an email
// address) and the role the roster gives them now.
type Actor struct {
	// ID is the roster identifier, sent to the core as staff_id.
	ID string
	// Role is the staff role.
	Role Role
}

// Can reports whether the actor holds permission. An invalid role holds none.
func (a Actor) Can(permission Permission) bool {
	return a.ID != "" && a.Role.Valid() && slices.Contains(rolePermissions[a.Role], permission)
}
