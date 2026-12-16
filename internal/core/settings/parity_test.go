package settings_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/ctl"
	"github.com/meghrazchi/concord/internal/staff/stafftest"
	"github.com/meghrazchi/concord/internal/tools"
)

// ADR-032 parity: a setting or an RPC of the settings catalog that has no
// concordctl command and no agent tool is a gap, unless it is exempted here
// with a written reason. The test reads the registry, the generated service
// descriptors, the concordctl usage text and the tool registry, so a new
// setting or RPC fails it until a person has decided.

// surface says how one RPC is reached by people and agents.
type surface struct {
	// command is the concordctl command (as in its usage text); empty with
	// commandExemption set.
	command string
	// tool is the registered agent tool; empty with toolExemption set.
	tool string
	// commandExemption and toolExemption say why there is none.
	commandExemption, toolExemption string
}

const noPlatformSettingTool = "the ADR-026 staff MCP write list has no platform setting write: platform values change through concordctl and the console"

// rpcSurfaces has one row per RPC of SettingsService and per settings RPC of
// AdminService.
var rpcSurfaces = map[string]surface{
	"concord.core.v1.SettingsService/ListSettings":  {command: "settings list", tool: "settings.list"},
	"concord.core.v1.SettingsService/GetSetting":    {command: "settings get", tool: "settings.get"},
	"concord.core.v1.SettingsService/UpdateSetting": {command: "settings set", tool: "settings.update"},
	"concord.core.v1.SettingsService/ResetSetting":  {command: "settings reset", tool: "settings.update"},

	"concord.core.v1.AdminService/GetOrganizationSettings": {command: "admin settings show", tool: "admin.settings_get"},
	"concord.core.v1.AdminService/SetSettingOverride":      {command: "admin settings override", tool: "admin.settings_override"},
	"concord.core.v1.AdminService/ClearSettingOverride":    {command: "admin settings clear-override", tool: "admin.settings_clear_override"},
	"concord.core.v1.AdminService/SetPlatformSetting":      {command: "admin settings platform-set", toolExemption: noPlatformSettingTool},
}

// settingExemptions lists registered settings the organization does not see,
// so no organization command or tool reaches them.
var settingExemptions = map[string]string{
	settings.KeyMFARequired:           "recorded for every organization but enforced by no login or session check yet; shown to organizations once it is",
	settings.KeyMaxGiftCreditPerGrant: "staff only: it caps what staff may grant in one gift credit (ADR-027, credits and gift credits); an organization never writes credits",
}

func settingsRPCs(t *testing.T) []string {
	t.Helper()
	var names []string
	collect := func(service protoreflect.ServiceDescriptor, onlySettings bool) {
		methods := service.Methods()
		for i := range methods.Len() {
			method := methods.Get(i)
			if onlySettings && !strings.Contains(string(method.Name()), "Setting") {
				continue
			}
			names = append(names, string(service.FullName())+"/"+string(method.Name()))
		}
	}
	settingsFile := corev1.File_concord_core_v1_settings_proto.Services()
	for i := range settingsFile.Len() {
		collect(settingsFile.Get(i), false)
	}
	admin := corev1.File_concord_core_v1_admin_proto.Services()
	for i := range admin.Len() {
		collect(admin.Get(i), true)
	}
	return names
}

func usageOf(t *testing.T, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	code := ctl.RunIO(t.Context(), args, ctl.IO{Stdout: &out, Stderr: &out})
	require.Equal(t, ctl.ExitOK, code, out.String())
	return out.String()
}

func TestEverySettingsRPCHasACommandAndAToolOrAReason(t *testing.T) {
	t.Parallel()
	registry, err := tools.NewDefaultRegistry(tools.Core{})
	require.NoError(t, err)
	settingsUsage, adminUsage := usageOf(t, "settings", "help"), usageOf(t, "admin", "settings", "help")

	rpcs := settingsRPCs(t)
	require.NotEmpty(t, rpcs)
	for _, rpc := range rpcs {
		row, ok := rpcSurfaces[rpc]
		require.True(t, ok, "%s has no row in rpcSurfaces: give it a concordctl command and a tool, or exempt it with a reason", rpc)

		if row.command == "" {
			assert.NotEmpty(t, row.commandExemption, "%s: no command needs a reason", rpc)
		} else {
			usage, action := settingsUsage, strings.TrimPrefix(row.command, "settings ")
			if strings.HasPrefix(row.command, "admin settings ") {
				usage, action = adminUsage, strings.TrimPrefix(row.command, "admin settings ")
			}
			assert.Contains(t, usage, "\n  "+action+" ", "%s: concordctl %q is not in its usage text", rpc, row.command)
		}

		if row.tool == "" {
			assert.NotEmpty(t, row.toolExemption, "%s: no tool needs a reason", rpc)
		} else {
			_, registered := registry.Lookup(row.tool)
			if !registered {
				_, registered = stafftest.Registry(t).Lookup(row.tool)
			}
			assert.True(t, registered, "%s: tool %q is not registered", rpc, row.tool)
		}
	}
	for rpc := range rpcSurfaces {
		assert.Contains(t, rpcs, rpc, "rpcSurfaces names an RPC that does not exist")
	}
}

func TestEveryRegisteredSettingIsReachableOrExempt(t *testing.T) {
	t.Parallel()
	registry, err := settings.Default()
	require.NoError(t, err)
	toolRegistry, err := tools.NewDefaultRegistry(tools.Core{})
	require.NoError(t, err)
	for _, name := range []string{"settings.list", "settings.get", "settings.update"} {
		_, ok := toolRegistry.Lookup(name)
		require.True(t, ok, "%s serves every visible setting by key", name)
	}

	for _, setting := range registry.All() {
		if reasonText, exempt := settingExemptions[setting.Key]; exempt {
			assert.NotEmpty(t, reasonText, "%s: an exemption needs a reason", setting.Key)
			continue
		}
		assert.True(t, setting.VisibleToOrg, "%s is hidden from organizations, so no command or tool reaches it: show it or add it to settingExemptions with a reason", setting.Key)
		assert.NotEmpty(t, setting.StaffRoles, "%s must be overridable by staff through concordctl admin settings override", setting.Key)
	}
	for key := range settingExemptions {
		_, ok := registry.Lookup(key)
		assert.True(t, ok, "settingExemptions names %q, which is not registered", key)
	}
}
