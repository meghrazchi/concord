package toolstest

import (
	"context"
	"sort"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Keys of the fake settings: the quota is editable between 1 and 1000, the
// budget is held by a staff override.
const (
	SettingQuotaKey  = "sending.daily_quota"
	SettingBudgetKey = "sending.mcp_hourly_budget"
)

func seedSettings() map[string]*corev1.Setting {
	return map[string]*corev1.Setting{
		SettingQuotaKey: {
			Key: SettingQuotaKey, Category: "sending", Description: "Messages the organization may send per UTC day.",
			Type: corev1.SettingType_SETTING_TYPE_INT, Value: structpb.NewNumberValue(500), Source: corev1.SettingSource_SETTING_SOURCE_PLAN,
			Plan: "starter", Range: &corev1.SettingRange{Min: structpb.NewNumberValue(1), Max: structpb.NewNumberValue(1000)},
			Editable: true, Sensitive: true,
		},
		SettingBudgetKey: {
			Key: SettingBudgetKey, Category: "sending", Description: "Recipients an agent key may send per hour.",
			Type: corev1.SettingType_SETTING_TYPE_INT, Value: structpb.NewNumberValue(50), Source: corev1.SettingSource_SETTING_SOURCE_OVERRIDE,
			Range:    &corev1.SettingRange{Min: structpb.NewNumberValue(1), Max: structpb.NewNumberValue(100)},
			Editable: false, Sensitive: true,
		},
	}
}

// SettingUpdates returns copies of the recorded UpdateSetting requests.
func (c *Core) SettingUpdates() []*corev1.UpdateSettingRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*corev1.UpdateSettingRequest, 0, len(c.settingUpdates))
	for _, req := range c.settingUpdates {
		out = append(out, proto.CloneOf(req))
	}
	return out
}

// SettingResets returns the keys of the recorded ResetSetting requests.
func (c *Core) SettingResets() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.settingResets...)
}

// ListSettings implements SettingsService (settings:read), in key order.
func (c *Core) ListSettings(_ context.Context, req *connect.Request[corev1.ListSettingsRequest]) (*connect.Response[corev1.ListSettingsResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "settings:read"); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(c.Settings))
	for key, setting := range c.Settings {
		if req.Msg.GetCategory() == "" || setting.GetCategory() == req.Msg.GetCategory() {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	settings := make([]*corev1.Setting, 0, len(keys))
	for _, key := range keys {
		settings = append(settings, proto.CloneOf(c.Settings[key]))
	}
	items, page, err := pageOf(settings, req.Msg.GetPage())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListSettingsResponse{Settings: items, Page: page}), nil
}

// GetSetting implements SettingsService (settings:read).
func (c *Core) GetSetting(_ context.Context, req *connect.Request[corev1.GetSettingRequest]) (*connect.Response[corev1.GetSettingResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "settings:read"); err != nil {
		return nil, err
	}
	setting, ok := c.Settings[req.Msg.GetKey()]
	if !ok {
		return nil, reason.Errorf(reason.NotFound, "setting not found")
	}
	return connect.NewResponse(&corev1.GetSettingResponse{Setting: proto.CloneOf(setting)}), nil
}

// UpdateSetting implements SettingsService (settings:write): a held setting
// is refused with SETTING_NOT_EDITABLE and a number outside the range with
// SETTING_OUT_OF_RANGE.
func (c *Core) UpdateSetting(_ context.Context, req *connect.Request[corev1.UpdateSettingRequest]) (*connect.Response[corev1.UpdateSettingResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "settings:write"); err != nil {
		return nil, err
	}
	setting, ok := c.Settings[req.Msg.GetKey()]
	if !ok {
		return nil, reason.Errorf(reason.NotFound, "setting not found")
	}
	if !setting.GetEditable() {
		return nil, reason.Errorf(reason.SettingNotEditable, "a staff override holds this setting")
	}
	number := req.Msg.GetValue().GetNumberValue()
	if number < setting.GetRange().GetMin().GetNumberValue() || number > setting.GetRange().GetMax().GetNumberValue() {
		return nil, reason.Errorf(reason.SettingOutOfRange, "the value of "+setting.GetKey()+" must be between 1 and 1000")
	}
	c.settingUpdates = append(c.settingUpdates, proto.CloneOf(req.Msg))
	setting.Value = proto.CloneOf(req.Msg.GetValue())
	setting.Source = corev1.SettingSource_SETTING_SOURCE_ORGANIZATION
	return connect.NewResponse(&corev1.UpdateSettingResponse{Setting: proto.CloneOf(setting)}), nil
}

// ResetSetting implements SettingsService (settings:write).
func (c *Core) ResetSetting(_ context.Context, req *connect.Request[corev1.ResetSettingRequest]) (*connect.Response[corev1.ResetSettingResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "settings:write"); err != nil {
		return nil, err
	}
	setting, ok := c.Settings[req.Msg.GetKey()]
	if !ok {
		return nil, reason.Errorf(reason.NotFound, "setting not found")
	}
	c.settingResets = append(c.settingResets, req.Msg.GetKey())
	setting.Value = structpb.NewNumberValue(500)
	setting.Source = corev1.SettingSource_SETTING_SOURCE_PLAN
	return connect.NewResponse(&corev1.ResetSettingResponse{Setting: proto.CloneOf(setting)}), nil
}

// GetCredits implements CreditService (credits:read): c.Credits, or an empty
// ledger when it is nil.
func (c *Core) GetCredits(_ context.Context, req *connect.Request[corev1.GetCreditsRequest]) (*connect.Response[corev1.GetCreditsResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "credits:read"); err != nil {
		return nil, err
	}
	if c.Credits == nil {
		return connect.NewResponse(&corev1.GetCreditsResponse{Currency: "usd"}), nil
	}
	return connect.NewResponse(proto.CloneOf(c.Credits)), nil
}
