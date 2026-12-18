package tools_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/toolstest"
)

func TestInvokeSettingsListAndGet(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)

	res := testEnv.invoke(t, "settings.list", `{"category":"sending","limit":1}`)
	require.False(t, res.IsError, res.Fix)
	content := asMap(t, res.Content)
	assert.Len(t, content["settings"], 1)
	assert.NotEmpty(t, content["next_cursor"], "the second setting is on the next page")
	first := asMap(t, content["settings"].([]any)[0])
	assert.Equal(t, toolstest.SettingQuotaKey, first["key"], "key order")

	res = testEnv.invoke(t, "settings.get", `{"key":"sending.daily_quota"}`)
	require.False(t, res.IsError, res.Fix)
	setting := asMap(t, asMap(t, res.Content)["setting"])
	assert.EqualValues(t, 500, setting["value"])
	assert.Equal(t, "plan", setting["source"])
	assert.Equal(t, true, setting["editable"])
	assert.EqualValues(t, 1000, asMap(t, setting["range"])["max"])

	res = testEnv.invoke(t, "settings.get", `{"key":"no.such_setting"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.NotFound, res.Reason)

	for name, input := range map[string]string{
		"bad key":       `{"key":"Sending Daily"}`,
		"no key":        `{}`,
		"unknown field": `{"key":"sending.daily_quota","org":"org_b"}`,
	} {
		res = testEnv.invoke(t, "settings.get", input)
		require.True(t, res.IsError, name)
		assert.Equal(t, reason.InvalidArgument, res.Reason, name)
	}
}

func TestInvokeSettingsUpdateNeedsConfirmation(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)

	res := testEnv.invoke(t, "settings.update", `{"key":"sending.daily_quota","value":"250"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason)
	assert.Contains(t, res.Fix, "CONFIRMATION_REQUIRED")
	assert.Empty(t, testEnv.fake.SettingUpdates(), "nothing changes without confirmation")

	res = testEnv.invoke(t, "settings.update", `{"key":"sending.daily_quota","value":"250","confirm":true}`)
	require.False(t, res.IsError, res.Fix)
	assert.EqualValues(t, 250, asMap(t, asMap(t, res.Content)["setting"])["value"])
	updates := testEnv.fake.SettingUpdates()
	require.Len(t, updates, 1)
	assert.InDelta(t, 250, updates[0].GetValue().GetNumberValue(), 0, "text 250 reaches the core as a number")
	assert.Equal(t, "req_test", updates[0].GetRequestId())
}

func TestInvokeSettingsUpdateResetsAndRefuses(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)

	res := testEnv.invoke(t, "settings.update", `{"key":"sending.daily_quota","reset":true,"confirm":true}`)
	require.False(t, res.IsError, res.Fix)
	assert.Equal(t, []string{"sending.daily_quota"}, testEnv.fake.SettingResets())
	assert.Empty(t, testEnv.fake.SettingUpdates())

	res = testEnv.invoke(t, "settings.update", `{"key":"sending.daily_quota","value":"99999","confirm":true}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.SettingOutOfRange, res.Reason)

	res = testEnv.invoke(t, "settings.update", `{"key":"sending.mcp_hourly_budget","value":"10","confirm":true}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.SettingNotEditable, res.Reason)

	for name, input := range map[string]string{
		"neither":    `{"key":"sending.daily_quota","confirm":true}`,
		"both":       `{"key":"sending.daily_quota","value":"5","reset":true,"confirm":true}`,
		"not a text": `{"key":"sending.daily_quota","value":5,"confirm":true}`,
	} {
		res = testEnv.invoke(t, "settings.update", input)
		require.True(t, res.IsError, name)
		assert.Equal(t, reason.InvalidArgument, res.Reason, name)
	}
}

func TestSettingsToolsNeedTheirScopes(t *testing.T) {
	t.Parallel()
	readOnly := newEnv(t, nil, "settings:read", "audit:write")
	assert.False(t, readOnly.invoke(t, "settings.list", `{}`).IsError)
	res := readOnly.invoke(t, "settings.update", `{"key":"sending.daily_quota","value":"5","confirm":true}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.UnauthorizedScope, res.Reason)

	none := newEnv(t, nil, "audit:write", "dns:read")
	res = none.invoke(t, "settings.get", `{"key":"sending.daily_quota"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.UnauthorizedScope, res.Reason)
}

// TestNoStaffSettingIsATool guards that overrides and platform values stay
// staff actions: no tool offers them, and the update tool takes no
// organization or ticket argument.
func TestNoStaffSettingIsATool(t *testing.T) {
	t.Parallel()
	reg, err := tools.NewDefaultRegistry(tools.Core{})
	require.NoError(t, err)
	for _, tool := range reg.Tools() {
		assert.NotContains(t, tool.Name, "override", tool.Name)
		assert.NotContains(t, tool.Name, "platform", tool.Name)
	}
	update, ok := reg.Lookup("settings.update")
	require.True(t, ok)
	assert.Equal(t, tools.RiskWrite, update.Risk)
	assert.NotNil(t, update.Confirmation)
	assert.JSONEq(t, `"settings:write"`, `"`+update.Scope+`"`)
	assert.NotContains(t, string(update.InputSchema), "ticket")
	assert.NotContains(t, string(update.InputSchema), "org_id")
}
