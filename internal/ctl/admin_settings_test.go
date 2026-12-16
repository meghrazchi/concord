package ctl_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/ctl"
)

// fakeAdminSettings answers the staff settings RPCs and keeps the requests.
type fakeAdminSettings struct {
	fakeAdmin
	shown    *corev1.GetOrganizationSettingsRequest
	override *corev1.SetSettingOverrideRequest
	cleared  *corev1.ClearSettingOverrideRequest
	platform *corev1.SetPlatformSettingRequest
}

func staffSetting(key string, value float64) *corev1.StaffSetting {
	return &corev1.StaffSetting{
		Setting:           &corev1.Setting{Key: key, Value: structpb.NewNumberValue(value), Source: corev1.SettingSource_SETTING_SOURCE_OVERRIDE},
		OrganizationValue: structpb.NewNumberValue(100),
		Override:          &corev1.SettingOverride{CreatedBy: "staff_ada", Ticket: "SUP-9", ExpireTime: nil},
	}
}

func (f *fakeAdminSettings) GetOrganizationSettings(_ context.Context, r *connect.Request[corev1.GetOrganizationSettingsRequest]) (*connect.Response[corev1.GetOrganizationSettingsResponse], error) {
	f.note("show", r.Msg.GetOrgId(), r.Header())
	f.shown = r.Msg
	return connect.NewResponse(&corev1.GetOrganizationSettingsResponse{Settings: []*corev1.StaffSetting{staffSetting("sending.daily_quota", 9000)}}), f.err
}

func (f *fakeAdminSettings) SetSettingOverride(_ context.Context, r *connect.Request[corev1.SetSettingOverrideRequest]) (*connect.Response[corev1.SetSettingOverrideResponse], error) {
	f.note("override", r.Msg.GetOrgId(), r.Header())
	f.override = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&corev1.SetSettingOverrideResponse{Setting: staffSetting(r.Msg.GetKey(), 9000)}), nil
}

func (f *fakeAdminSettings) ClearSettingOverride(_ context.Context, r *connect.Request[corev1.ClearSettingOverrideRequest]) (*connect.Response[corev1.ClearSettingOverrideResponse], error) {
	f.note("clear-override", r.Msg.GetOrgId(), r.Header())
	f.cleared = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&corev1.ClearSettingOverrideResponse{Setting: staffSetting(r.Msg.GetKey(), 100)}), nil
}

func (f *fakeAdminSettings) SetPlatformSetting(_ context.Context, r *connect.Request[corev1.SetPlatformSettingRequest]) (*connect.Response[corev1.SetPlatformSettingResponse], error) {
	f.note("platform-set", "", r.Header())
	f.platform = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&corev1.SetPlatformSettingResponse{
		Key: r.Msg.GetKey(), Value: r.Msg.GetValue(), PlatformValueSet: r.Msg.GetValue() != nil,
	}), nil
}

func TestAdminSettingsActions(t *testing.T) {
	t.Parallel()
	core := &fakeAdminSettings{}
	env := map[string]string{"CONCORD_CORE_URL": adminSettingsServer(t, core) + "/", "CONCORD_ADMIN_TOKEN": adminToken}

	code, out, errOut := runAdmin(t, env, "settings", "show", "--staff", "staff_ada", "org_1", "sending.daily_quota")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "sending.daily_quota = 9000 (override, organization value 100, override by staff_ada ticket SUP-9)")
	assert.Equal(t, "Bearer "+adminToken, core.auth)
	assert.Equal(t, "staff_ada", core.shown.GetStaffId())
	assert.Equal(t, "sending.daily_quota", core.shown.GetKey())

	code, out, errOut = runAdmin(t, env, "settings", "override", "--staff", "staff_ada", "--reason", "launch week", "--ticket", "SUP-9", "--expires", "72h", "org_1", "sending.daily_quota", "9000")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "override set: sending.daily_quota")
	assert.InDelta(t, 9000, core.override.GetValue().GetNumberValue(), 0)
	assert.Equal(t, "launch week", core.override.GetReason())
	assert.Equal(t, "SUP-9", core.override.GetTicket())
	assert.WithinDuration(t, time.Now().Add(72*time.Hour), core.override.GetExpireTime().AsTime(), time.Minute)

	code, _, errOut = runAdmin(t, env, "settings", "override", "--staff", "s", "--reason", "r", "--ticket", "T", "--expires", "2027-01-05T10:00:00Z", "org_1", "sending.daily_quota", "1")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Equal(t, 2027, core.override.GetExpireTime().AsTime().Year())

	code, out, errOut = runAdmin(t, env, "settings", "clear-override", "--staff", "staff_ada", "--reason", "done", "--ticket", "SUP-9", "org_1", "sending.daily_quota")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "override cleared")
	assert.Equal(t, "done", core.cleared.GetReason())

	code, out, errOut = runAdmin(t, env, "settings", "platform-set", "--staff", "staff_ada", "sending.mcp_hourly_budget", "20")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "platform value of sending.mcp_hourly_budget is now 20")
	code, out, errOut = runAdmin(t, env, "settings", "platform-set", "--staff", "staff_ada", "sending.mcp_hourly_budget", "null")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "removed")
	assert.Nil(t, core.platform.GetValue())
}

func TestAdminSettingsRefusalsAndUsage(t *testing.T) {
	t.Parallel()
	core := &fakeAdminSettings{fakeAdmin: fakeAdmin{err: connect.NewError(connect.CodeFailedPrecondition, assert.AnError)}}
	env := map[string]string{"CONCORD_CORE_URL": adminSettingsServer(t, core), "CONCORD_ADMIN_TOKEN": adminToken}

	code, _, errOut := runAdmin(t, env, "settings", "override", "--staff", "s", "--reason", "r", "--ticket", "T", "org_1", "sending.daily_quota", "1")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "failed_precondition")
	assert.NotContains(t, errOut, adminToken)

	for name, args := range map[string][]string{
		"no action":           {"settings"},
		"unknown action":      {"settings", "frobnicate"},
		"no staff":            {"settings", "show", "org_1"},
		"override no reason":  {"settings", "override", "--staff", "s", "--ticket", "T", "org_1", "k", "1"},
		"override no ticket":  {"settings", "override", "--staff", "s", "--reason", "r", "org_1", "k", "1"},
		"clear no ticket":     {"settings", "clear-override", "--staff", "s", "--reason", "r", "org_1", "k"},
		"bad expiry":          {"settings", "override", "--staff", "s", "--reason", "r", "--ticket", "T", "--expires", "soon", "org_1", "k", "1"},
		"past expiry":         {"settings", "override", "--staff", "s", "--reason", "r", "--ticket", "T", "--expires", "-1h", "org_1", "k", "1"},
		"missing value":       {"settings", "override", "--staff", "s", "--reason", "r", "--ticket", "T", "org_1", "k"},
		"platform-set no key": {"settings", "platform-set", "--staff", "s"},
	} {
		code, _, _ := runAdmin(t, env, args...)
		assert.Equal(t, ctl.ExitUsage, code, name)
	}
	code, out, _ := runAdmin(t, env, "settings", "help")
	assert.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, "clear-override")
	code, _, errOut = runAdmin(t, map[string]string{}, "settings", "show", "--staff", "s", "org_1")
	assert.Equal(t, ctl.ExitUsage, code)
	assert.Contains(t, errOut, "CONCORD_CORE_URL")
}

func adminSettingsServer(t *testing.T, core *fakeAdminSettings) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewAdminServiceHandler(core))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}
