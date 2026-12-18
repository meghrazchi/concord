package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/settings"
)

// SettingsUseCases is what the SettingsService handler needs (implemented
// by *settings.Service). The use case checks the scopes of each call.
type SettingsUseCases interface {
	// List returns a page of the visible settings.
	List(ctx context.Context, p model.Principal, q settings.ListQuery) (settings.Page, error)
	// Get returns one visible setting.
	Get(ctx context.Context, p model.Principal, key string) (settings.View, error)
	// Update sets or, with a nil value, resets the organization's value.
	Update(ctx context.Context, p model.Principal, in settings.UpdateInput) (settings.View, error)
}

// StaffSettingsUseCases is what the settings RPCs of AdminService need
// (implemented by *settings.Service).
type StaffSettingsUseCases interface {
	// StaffSettings returns one organization's effective settings.
	StaffSettings(ctx context.Context, staff settings.Staff, orgID model.OrgID, key string) ([]settings.StaffView, error)
	// SetOverride makes a staff override.
	SetOverride(ctx context.Context, staff settings.Staff, in settings.OverrideInput) (settings.StaffView, error)
	// ClearOverride removes a staff override.
	ClearOverride(ctx context.Context, staff settings.Staff, orgID model.OrgID, key, reason, ticket, requestID string) (settings.StaffView, error)
	// SetPlatform sets or, with a nil value, removes a platform value.
	SetPlatform(ctx context.Context, staff settings.Staff, key string, value any) (settings.PlatformValue, error)
}

var (
	_ SettingsUseCases      = (*settings.Service)(nil)
	_ StaffSettingsUseCases = (*settings.Service)(nil)
)

// SettingsHandler implements corev1connect.SettingsServiceHandler.
type SettingsHandler struct {
	uc  SettingsUseCases
	log *slog.Logger
}

var _ corev1connect.SettingsServiceHandler = (*SettingsHandler)(nil)

// NewSettingsHandler returns the handler (log may be nil).
func NewSettingsHandler(uc SettingsUseCases, log *slog.Logger) *SettingsHandler {
	return &SettingsHandler{uc: uc, log: orDiscard(log)}
}

// authenticate returns the caller; the use case checks its scopes.
func (h *SettingsHandler) authenticate(ctx context.Context, proc string) (model.Principal, error) {
	principal, err := RequirePrincipal(ctx)
	if err != nil {
		return model.Principal{}, identFail(ctx, h.log, proc, err)
	}
	return principal, nil
}

// ListSettings lists the settings the organization may see (settings:read).
func (h *SettingsHandler) ListSettings(ctx context.Context, req *connect.Request[corev1.ListSettingsRequest]) (*connect.Response[corev1.ListSettingsResponse], error) {
	const proc = corev1connect.SettingsServiceListSettingsProcedure
	principal, err := h.authenticate(ctx, proc)
	if err != nil {
		return nil, err
	}
	page := identPageRequest(req.Msg.GetPage())
	page.Size = min(page.Size, settings.MaxPageSize)
	listed, err := h.uc.List(ctx, principal, settings.ListQuery{Category: req.Msg.GetCategory(), Limit: page.Size, After: page.Cursor})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.Setting, len(listed.Items))
	for i := range listed.Items {
		out[i] = settingMessage(&listed.Items[i])
	}
	return connect.NewResponse(&corev1.ListSettingsResponse{Settings: out, Page: identPageResponse(listed.NextAfter)}), nil
}

// GetSetting returns one setting (settings:read).
func (h *SettingsHandler) GetSetting(ctx context.Context, req *connect.Request[corev1.GetSettingRequest]) (*connect.Response[corev1.GetSettingResponse], error) {
	const proc = corev1connect.SettingsServiceGetSettingProcedure
	principal, err := h.authenticate(ctx, proc)
	if err != nil {
		return nil, err
	}
	view, err := h.uc.Get(ctx, principal, req.Msg.GetKey())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetSettingResponse{Setting: settingMessage(&view)}), nil
}

// UpdateSetting sets the organization's value (settings:write).
func (h *SettingsHandler) UpdateSetting(ctx context.Context, req *connect.Request[corev1.UpdateSettingRequest]) (*connect.Response[corev1.UpdateSettingResponse], error) {
	const proc = corev1connect.SettingsServiceUpdateSettingProcedure
	principal, err := h.authenticate(ctx, proc)
	if err != nil {
		return nil, err
	}
	value := req.Msg.GetValue().AsInterface()
	if value == nil {
		return nil, identFail(ctx, h.log, proc, model.Invalid("value", "is required; use ResetSetting to return to the plan or default value"))
	}
	view, err := h.uc.Update(ctx, principal, settings.UpdateInput{Key: req.Msg.GetKey(), Value: value, RequestID: req.Msg.GetRequestId()})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.UpdateSettingResponse{Setting: settingMessage(&view)}), nil
}

// ResetSetting removes the organization's value (settings:write).
func (h *SettingsHandler) ResetSetting(ctx context.Context, req *connect.Request[corev1.ResetSettingRequest]) (*connect.Response[corev1.ResetSettingResponse], error) {
	const proc = corev1connect.SettingsServiceResetSettingProcedure
	principal, err := h.authenticate(ctx, proc)
	if err != nil {
		return nil, err
	}
	view, err := h.uc.Update(ctx, principal, settings.UpdateInput{Key: req.Msg.GetKey(), RequestID: req.Msg.GetRequestId()})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ResetSettingResponse{Setting: settingMessage(&view)}), nil
}

// jsonValue converts a typed setting value to protobuf's Value; a value
// the catalog never produces becomes null.
func jsonValue(setting *settings.Setting, value any) *structpb.Value {
	if value == nil {
		return nil
	}
	out, err := structpb.NewValue(setting.JSONValue(value))
	if err != nil {
		return structpb.NewNullValue()
	}
	return out
}

func settingType(t settings.Type) corev1.SettingType {
	switch t {
	case settings.TypeInt:
		return corev1.SettingType_SETTING_TYPE_INT
	case settings.TypeBool:
		return corev1.SettingType_SETTING_TYPE_BOOL
	case settings.TypeDuration:
		return corev1.SettingType_SETTING_TYPE_DURATION
	case settings.TypeEnum:
		return corev1.SettingType_SETTING_TYPE_ENUM
	case settings.TypeString:
		return corev1.SettingType_SETTING_TYPE_STRING
	case settings.TypeEnumList:
		return corev1.SettingType_SETTING_TYPE_ENUM_LIST
	}
	return corev1.SettingType_SETTING_TYPE_UNSPECIFIED
}

func settingSource(s settings.Source) corev1.SettingSource {
	switch s {
	case settings.SourceDefault:
		return corev1.SettingSource_SETTING_SOURCE_DEFAULT
	case settings.SourcePlan:
		return corev1.SettingSource_SETTING_SOURCE_PLAN
	case settings.SourceOrganization:
		return corev1.SettingSource_SETTING_SOURCE_ORGANIZATION
	case settings.SourceOverride:
		return corev1.SettingSource_SETTING_SOURCE_OVERRIDE
	}
	return corev1.SettingSource_SETTING_SOURCE_UNSPECIFIED
}

func effectiveMessage(effective *settings.Effective, editable bool) *corev1.Setting {
	setting := effective.Setting
	return &corev1.Setting{
		Key: setting.Key, Category: setting.Category, Description: setting.Description, Type: settingType(setting.Type),
		Value: jsonValue(setting, effective.Value), Source: settingSource(effective.Source), Plan: effective.PlanName,
		Range: &corev1.SettingRange{
			Min: jsonValue(setting, effective.OrgRange.Min), Max: jsonValue(setting, effective.OrgRange.Max),
			Allowed: effective.OrgRange.Allowed, MaxLength: int32(effective.OrgRange.MaxLen), //nolint:gosec // G115: bounded by model.MaxSettingValueLen.
		},
		Editable: editable, Sensitive: setting.Sensitive,
	}
}

func settingMessage(view *settings.View) *corev1.Setting {
	return effectiveMessage(&view.Effective, view.Editable)
}

func staffSettingMessage(view *settings.StaffView) *corev1.StaffSetting {
	out := &corev1.StaffSetting{
		Setting: effectiveMessage(&view.Effective, false), OrganizationValue: jsonValue(view.Setting, view.OrgValue),
	}
	if stored := view.StoredOverride; stored != nil {
		value, err := view.Setting.Decode(stored.Value)
		if err != nil {
			value = nil
		}
		out.Override = &corev1.SettingOverride{
			Value: jsonValue(view.Setting, value), Reason: stored.Reason, Ticket: stored.Ticket, CreatedBy: stored.CreatedBy,
			CreateTime: identTimestamp(stored.CreatedAt), ExpireTime: identTimestamp(stored.ExpiresAt), Expired: view.Expired,
		}
	}
	return out
}

// admitStaff admits the admin service and names the staff acting for it.
// Until the platform_staff table of ADR-026 exists the admin service token
// is the staff admin role; staffID is the operator the caller names.
func (h *AdminHandler) admitStaff(ctx context.Context, proc, staffID string) (settings.Staff, error) {
	svc, err := RequireServicePrincipal(ctx)
	if err == nil && svc.Name != AdminService {
		err = model.ErrPermissionDenied
	}
	if err == nil && h.settings == nil {
		err = model.ErrNotFound
	}
	if err != nil {
		return settings.Staff{}, identFail(ctx, h.log, proc, err)
	}
	return settings.Staff{ID: staffID, Role: settings.StaffAdmin}, nil
}

// GetOrganizationSettings returns one organization's effective settings.
func (h *AdminHandler) GetOrganizationSettings(ctx context.Context, req *connect.Request[corev1.GetOrganizationSettingsRequest]) (*connect.Response[corev1.GetOrganizationSettingsResponse], error) {
	const proc = corev1connect.AdminServiceGetOrganizationSettingsProcedure
	staff, err := h.admitStaff(ctx, proc, req.Msg.GetStaffId())
	if err != nil {
		return nil, err
	}
	org, err := model.ParseOrgID(req.Msg.GetOrgId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	views, err := h.settings.StaffSettings(ctx, staff, org, req.Msg.GetKey())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.StaffSetting, len(views))
	for i := range views {
		out[i] = staffSettingMessage(&views[i])
	}
	return connect.NewResponse(&corev1.GetOrganizationSettingsResponse{Settings: out}), nil
}

// SetSettingOverride makes a staff override.
func (h *AdminHandler) SetSettingOverride(ctx context.Context, req *connect.Request[corev1.SetSettingOverrideRequest]) (*connect.Response[corev1.SetSettingOverrideResponse], error) {
	const proc = corev1connect.AdminServiceSetSettingOverrideProcedure
	msg := req.Msg
	staff, err := h.admitStaff(ctx, proc, msg.GetStaffId())
	if err != nil {
		return nil, err
	}
	org, err := model.ParseOrgID(msg.GetOrgId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if msg.GetValue() == nil || msg.GetValue().AsInterface() == nil {
		return nil, identFail(ctx, h.log, proc, model.Invalid("value", "is required"))
	}
	input := settings.OverrideInput{
		OrgID: org, Key: msg.GetKey(), Value: msg.GetValue().AsInterface(), Reason: msg.GetReason(), Ticket: msg.GetTicket(),
		RequestID: msg.GetRequestId(),
	}
	if msg.GetExpireTime() != nil {
		input.ExpiresAt = msg.GetExpireTime().AsTime()
	}
	view, err := h.settings.SetOverride(ctx, staff, input)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.SetSettingOverrideResponse{Setting: staffSettingMessage(&view)}), nil
}

// ClearSettingOverride removes a staff override.
func (h *AdminHandler) ClearSettingOverride(ctx context.Context, req *connect.Request[corev1.ClearSettingOverrideRequest]) (*connect.Response[corev1.ClearSettingOverrideResponse], error) {
	const proc = corev1connect.AdminServiceClearSettingOverrideProcedure
	msg := req.Msg
	staff, err := h.admitStaff(ctx, proc, msg.GetStaffId())
	if err != nil {
		return nil, err
	}
	org, err := model.ParseOrgID(msg.GetOrgId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	view, err := h.settings.ClearOverride(ctx, staff, org, msg.GetKey(), msg.GetReason(), msg.GetTicket(), msg.GetRequestId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ClearSettingOverrideResponse{Setting: staffSettingMessage(&view)}), nil
}

// SetPlatformSetting sets or removes a platform value.
func (h *AdminHandler) SetPlatformSetting(ctx context.Context, req *connect.Request[corev1.SetPlatformSettingRequest]) (*connect.Response[corev1.SetPlatformSettingResponse], error) {
	const proc = corev1connect.AdminServiceSetPlatformSettingProcedure
	msg := req.Msg
	staff, err := h.admitStaff(ctx, proc, msg.GetStaffId())
	if err != nil {
		return nil, err
	}
	value, err := h.settings.SetPlatform(ctx, staff, msg.GetKey(), msg.GetValue().AsInterface())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.SetPlatformSettingResponse{
		Key: value.Setting.Key, Value: jsonValue(value.Setting, value.Value), PlatformValueSet: value.Set,
	}), nil
}
