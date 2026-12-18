package staffapi_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/ctl"
	"github.com/meghrazchi/concord/internal/staff/stafftest"
)

// ADR-032 parity for staff writes (ADR-026 addendum, verification): every
// state-changing AdminService RPC is reachable from the staff console API, the
// concordctl CLI and the staff MCP server, or carries a written reason why
// not. A new write RPC fails this test until a person has decided.

type staffWrite struct {
	// route is the staff API operation name; routeExemption says why none.
	route, routeExemption string
	// usage and action locate the concordctl command in a usage text.
	usage  []string
	action string
	// tool is the staff MCP tool; toolExemption says why none.
	tool, toolExemption string
}

const (
	legacyTrackingCertificate = "a staff override for platforms without certificate automation; the contract step removes the RPC, the CLI command and any console form (OPERATIONS.md)"
	noPlatformSettingTool     = "the ADR-026 staff MCP write list has no platform setting write"
	noSyncTool                = "the ADR-026 staff MCP write list has no payment-method sync"
)

var adminAction = []string{"admin", "help"}

var staffWrites = map[string]staffWrite{
	"SuspendOrganization":          {route: "org.suspend", usage: adminAction, action: "suspend", tool: "admin.org_suspend"},
	"ResumeOrganization":           {route: "org.resume", usage: adminAction, action: "resume", tool: "admin.org_resume"},
	"RestoreOrganization":          {route: "org.restore", usage: adminAction, action: "restore", tool: "admin.org_restore"},
	"SetOrganizationPlan":          {route: "org.set_plan", usage: adminAction, action: "plan", tool: "admin.org_set_plan"},
	"SetDomainTrackingCertificate": {routeExemption: legacyTrackingCertificate, usage: adminAction, action: "domain", toolExemption: legacyTrackingCertificate},
	"SetSettingOverride":           {route: "settings.override", usage: []string{"admin", "settings", "help"}, action: "override", tool: "admin.settings_override"},
	"ClearSettingOverride":         {route: "settings.clear_override", usage: []string{"admin", "settings", "help"}, action: "clear-override", tool: "admin.settings_clear_override"},
	"SetPlatformSetting":           {route: "platform_settings.set", usage: []string{"admin", "settings", "help"}, action: "platform-set", toolExemption: noPlatformSettingTool},
	"ResolveDomainDispute":         {route: "domain_disputes.resolve", usage: []string{"admin", "domains", "dispute", "help"}, action: "resolve", tool: "admin.domain_dispute_resolve"},
	"GrantCredit":                  {route: "credits.grant", usage: []string{"admin", "credits", "help"}, action: "grant", tool: "admin.credits_grant"},
	"ReverseCreditEntry":           {route: "credits.reverse", usage: []string{"admin", "credits", "help"}, action: "reverse", tool: "admin.credits_reverse"},
	"SyncBillingPaymentMethods":    {route: "billing.sync_payment_methods", usage: []string{"admin", "billing", "help"}, action: "sync", toolExemption: noSyncTool},
}

func isReadRPC(name string) bool {
	return strings.HasPrefix(name, "Get") || strings.HasPrefix(name, "List")
}

func TestEveryStaffWriteIsInTheConsoleTheCLIAndTheStaffMCPServerOrExempt(t *testing.T) {
	t.Parallel()
	routesByRPC := map[string]string{}
	for _, route := range newEnv(t).handler.Routes() {
		routesByRPC[strings.TrimPrefix(route.Backing, rpcPrefix)] = route.Name
	}
	registry := stafftest.Registry(t)

	methods := corev1.File_concord_core_v1_admin_proto.Services().ByName("AdminService").Methods()
	seen := map[string]bool{}
	for i := range methods.Len() {
		name := string(methods.Get(i).Name())
		seen[name] = true
		if isReadRPC(name) {
			continue
		}
		row, ok := staffWrites[name]
		require.True(t, ok, "AdminService/%s has no row in staffWrites: add it to the console, concordctl and the staff MCP server, or exempt it with a reason", name)

		if row.route == "" {
			assert.NotEmpty(t, row.routeExemption, "%s: no console route needs a reason", name)
		} else {
			assert.Equal(t, row.route, routesByRPC[name], "%s: the console route does not exist", name)
		}

		var usage bytes.Buffer
		code := ctl.RunIO(t.Context(), row.usage, ctl.IO{Stdout: &usage, Stderr: &usage})
		if len(row.usage) > len(adminAction) { // the top-level "admin help" prints its usage and exits non-zero
			require.Equal(t, ctl.ExitOK, code, usage.String())
		}
		assert.Contains(t, usage.String(), row.action, "%s: concordctl %q is not in its usage text", name, row.action)

		if row.tool == "" {
			assert.NotEmpty(t, row.toolExemption, "%s: no staff tool needs a reason", name)
		} else {
			tool, registered := registry.Lookup(row.tool)
			require.True(t, registered, "%s: staff tool %q is not registered", name, row.tool)
			assert.True(t, tool.ElicitationOnly, "%s: a staff write tool needs the confirmation", row.tool)
		}
	}
	for name := range staffWrites {
		assert.True(t, seen[name], "staffWrites names AdminService/%s, which does not exist", name)
	}
}

const rpcPrefix = "concord.core.v1.AdminService/"
