package rpc_test

import (
	"context"
	"crypto/rand"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// settingsOrgAuth authenticates every key as one organization holding scopes.
type settingsOrgAuth struct{ principal model.Principal }

func (auth settingsOrgAuth) Authenticate(context.Context, string) (model.Principal, error) {
	return auth.principal, nil
}

type settingsStack struct {
	tenant corev1connect.SettingsServiceClient
	admin  corev1connect.AdminServiceClient
	org    model.Organization
	store  *memory.Store
}

func newSettingsStack(t *testing.T, scopes ...model.Scope) *settingsStack {
	t.Helper()
	epoch := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	clk := clock.NewManual(epoch)
	store := memory.New()
	orgUUID, err := model.NewUUIDv7(epoch, rand.Reader)
	require.NoError(t, err)
	org := model.Organization{ID: model.NewOrgID(orgUUID), Slug: "acme", Name: "acme", TrustTier: model.TrustVerified, DailySendQuota: 2000, CreatedAt: epoch.Add(-time.Hour)}
	require.NoError(t, store.CreateOrganization(t.Context(), org))
	service, err := settings.New(settings.Deps{
		Settings: store, Orgs: store, Tx: store, Audit: audit.NewRecorder(idgen.New(clk), clk), Clock: clk,
	})
	require.NoError(t, err)
	adminAuth, err := rpc.NewServiceToken(rpc.AdminService, adminToken)
	require.NoError(t, err)
	mux := http.NewServeMux()
	log := slog.New(slog.DiscardHandler)
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator:      settingsOrgAuth{principal: model.Principal{OrgID: org.ID, CredentialID: model.NewCredentialID(model.UUID{1}), Kind: model.CredentialLive, Scopes: scopes}},
		AdminAuthenticator: adminAuth,
		Settings:           rpc.NewSettingsHandler(service, log),
		Admin:              rpc.NewAdminHandler(nil, log).WithSettings(service),
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &settingsStack{
		tenant: corev1connect.NewSettingsServiceClient(srv.Client(), srv.URL),
		admin:  corev1connect.NewAdminServiceClient(srv.Client(), srv.URL),
		org:    org, store: store,
	}
}

func rejectionReason(t *testing.T, err error) string {
	t.Helper()
	var connectErr *connect.Error
	require.ErrorAs(t, err, &connectErr)
	for _, detail := range connectErr.Details() {
		value, valueErr := detail.Value()
		require.NoError(t, valueErr)
		if info, ok := value.(interface{ GetReason() string }); ok {
			return info.GetReason()
		}
	}
	return ""
}

func TestSettingsRoundTrip(t *testing.T) {
	t.Parallel()
	stack := newSettingsStack(t, model.ScopeSettingsRead, model.ScopeSettingsWrite)
	ctx := t.Context()

	listed, err := stack.tenant.ListSettings(ctx, withToken(&corev1.ListSettingsRequest{}, "k"))
	require.NoError(t, err)
	assert.NotEmpty(t, listed.Msg.GetSettings())

	updated, err := stack.tenant.UpdateSetting(ctx, withToken(&corev1.UpdateSettingRequest{Key: "sending.daily_quota", Value: structpb.NewNumberValue(500)}, "k"))
	require.NoError(t, err)
	assert.InDelta(t, 500, updated.Msg.GetSetting().GetValue().GetNumberValue(), 0.5)
	assert.Equal(t, corev1.SettingSource_SETTING_SOURCE_ORGANIZATION, updated.Msg.GetSetting().GetSource())

	got, err := stack.tenant.GetSetting(ctx, withToken(&corev1.GetSettingRequest{Key: "sending.daily_quota"}, "k"))
	require.NoError(t, err)
	assert.InDelta(t, 500, got.Msg.GetSetting().GetValue().GetNumberValue(), 0.5)

	reset, err := stack.tenant.ResetSetting(ctx, withToken(&corev1.ResetSettingRequest{Key: "sending.daily_quota"}, "k"))
	require.NoError(t, err)
	assert.InDelta(t, 2000, reset.Msg.GetSetting().GetValue().GetNumberValue(), 0.5, "an unplanned organization falls back to its own quota")
}

func TestSettingsRefusals(t *testing.T) {
	t.Parallel()
	stack := newSettingsStack(t, model.ScopeSettingsRead, model.ScopeSettingsWrite)
	ctx := t.Context()

	_, err := stack.tenant.UpdateSetting(ctx, withToken(&corev1.UpdateSettingRequest{Key: "sending.daily_quota", Value: structpb.NewNumberValue(1e12)}, "k"))
	require.Error(t, err)
	assert.Equal(t, string(reason.SettingOutOfRange), rejectionReason(t, err))

	_, err = stack.tenant.UpdateSetting(ctx, withToken(&corev1.UpdateSettingRequest{Key: "sending.daily_quota"}, "k"))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "a null value is a reset, not an update")

	_, err = stack.tenant.GetSetting(ctx, withToken(&corev1.GetSettingRequest{Key: "no.such_key"}, "k"))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	readOnly := newSettingsStack(t, model.ScopeSettingsRead)
	_, err = readOnly.tenant.UpdateSetting(ctx, withToken(&corev1.UpdateSettingRequest{Key: "sending.daily_quota", Value: structpb.NewNumberValue(5)}, "k"))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))

	noScope := newSettingsStack(t)
	_, err = noScope.tenant.ListSettings(ctx, withToken(&corev1.ListSettingsRequest{}, "k"))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
}

func TestStaffOverrideThroughTheAdminService(t *testing.T) {
	t.Parallel()
	stack := newSettingsStack(t, model.ScopeSettingsRead, model.ScopeSettingsWrite)
	ctx := t.Context()
	orgID := string(stack.org.ID)

	set := &corev1.SetSettingOverrideRequest{
		OrgId: orgID, Key: "sending.daily_quota", Value: structpb.NewNumberValue(9000), Reason: "launch week", Ticket: "SUP-1",
		StaffId: "staff_ada", ExpireTime: timestamppb.New(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)),
	}
	_, err := stack.admin.SetSettingOverride(ctx, withToken(set, "wrong"))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "a tenant or wrong token cannot reach staff RPCs")

	overridden, err := stack.admin.SetSettingOverride(ctx, withToken(set, adminToken))
	require.NoError(t, err)
	assert.Equal(t, corev1.SettingSource_SETTING_SOURCE_OVERRIDE, overridden.Msg.GetSetting().GetSetting().GetSource())

	got, err := stack.tenant.GetSetting(ctx, withToken(&corev1.GetSettingRequest{Key: "sending.daily_quota"}, "k"))
	require.NoError(t, err)
	assert.InDelta(t, 9000, got.Msg.GetSetting().GetValue().GetNumberValue(), 0.5)
	assert.False(t, got.Msg.GetSetting().GetEditable(), "an override in force locks the organization's own value")

	_, err = stack.tenant.UpdateSetting(ctx, withToken(&corev1.UpdateSettingRequest{Key: "sending.daily_quota", Value: structpb.NewNumberValue(10)}, "k"))
	assert.Equal(t, string(reason.SettingNotEditable), rejectionReason(t, err))

	listed, err := stack.admin.GetOrganizationSettings(ctx, withToken(&corev1.GetOrganizationSettingsRequest{OrgId: orgID, StaffId: "staff_ada", Key: "sending.daily_quota"}, adminToken))
	require.NoError(t, err)
	require.Len(t, listed.Msg.GetSettings(), 1)

	cleared, err := stack.admin.ClearSettingOverride(ctx, withToken(&corev1.ClearSettingOverrideRequest{
		OrgId: orgID, Key: "sending.daily_quota", Reason: "done", Ticket: "SUP-1", StaffId: "staff_ada",
	}, adminToken))
	require.NoError(t, err)
	assert.Equal(t, corev1.SettingSource_SETTING_SOURCE_PLAN, cleared.Msg.GetSetting().GetSetting().GetSource())

	_, err = stack.admin.SetSettingOverride(ctx, withToken(&corev1.SetSettingOverrideRequest{OrgId: orgID, Key: "sending.daily_quota", Reason: "x", Ticket: "T", StaffId: "s"}, adminToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "an override needs a value")
	_, err = stack.admin.SetSettingOverride(ctx, withToken(&corev1.SetSettingOverrideRequest{OrgId: "bad", Key: "sending.daily_quota", Value: structpb.NewNumberValue(1), StaffId: "s"}, adminToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestPlatformSettingThroughTheAdminService(t *testing.T) {
	t.Parallel()
	stack := newSettingsStack(t, model.ScopeSettingsRead)
	ctx := t.Context()

	set, err := stack.admin.SetPlatformSetting(ctx, withToken(&corev1.SetPlatformSettingRequest{Key: "sending.mcp_hourly_budget", Value: structpb.NewNumberValue(20), StaffId: "staff_ada"}, adminToken))
	require.NoError(t, err)
	assert.True(t, set.Msg.GetPlatformValueSet())

	removed, err := stack.admin.SetPlatformSetting(ctx, withToken(&corev1.SetPlatformSettingRequest{Key: "sending.mcp_hourly_budget", StaffId: "staff_ada"}, adminToken))
	require.NoError(t, err)
	assert.False(t, removed.Msg.GetPlatformValueSet())

	_, err = stack.admin.SetPlatformSetting(ctx, withToken(&corev1.SetPlatformSettingRequest{Key: "sending.mcp_hourly_budget", Value: structpb.NewNumberValue(20)}, adminToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "the acting staff member is required")
}

func TestAdminSettingsAnswerNotFoundWhenNotWired(t *testing.T) {
	t.Parallel()
	adminAuth, err := rpc.NewServiceToken(rpc.AdminService, adminToken)
	require.NoError(t, err)
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{Authenticator: tenantAuth{}, AdminAuthenticator: adminAuth, Admin: rpc.NewAdminHandler(nil, nil)}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := corev1connect.NewAdminServiceClient(srv.Client(), srv.URL)
	_, err = client.GetOrganizationSettings(t.Context(), withToken(&corev1.GetOrganizationSettingsRequest{OrgId: "org_x", StaffId: "s"}, adminToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}
