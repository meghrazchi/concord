package httpapi_test

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

func testSetting() *corev1.Setting {
	return &corev1.Setting{
		Key: "sending.daily_quota", Category: "sending", Description: "Messages the organization may send per UTC day.",
		Type: corev1.SettingType_SETTING_TYPE_INT, Value: structpb.NewNumberValue(500), Source: corev1.SettingSource_SETTING_SOURCE_ORGANIZATION,
		Plan:  "starter",
		Range: &corev1.SettingRange{Min: structpb.NewNumberValue(1), Max: structpb.NewNumberValue(1000)}, Editable: true, Sensitive: true,
	}
}

func (f *fakeCore) ListSettings(_ context.Context, r *connect.Request[corev1.ListSettingsRequest]) (*connect.Response[corev1.ListSettingsResponse], error) {
	if err := f.record("ListSettings", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListSettingsResponse{
		Settings: []*corev1.Setting{testSetting()}, Page: &corev1.PageResponse{NextPageToken: "next"},
	}), nil
}

func (f *fakeCore) GetSetting(_ context.Context, r *connect.Request[corev1.GetSettingRequest]) (*connect.Response[corev1.GetSettingResponse], error) {
	if err := f.record("GetSetting", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetSettingResponse{Setting: testSetting()}), nil
}

func (f *fakeCore) UpdateSetting(_ context.Context, r *connect.Request[corev1.UpdateSettingRequest]) (*connect.Response[corev1.UpdateSettingResponse], error) {
	if err := f.record("UpdateSetting", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.UpdateSettingResponse{Setting: testSetting()}), nil
}

func (f *fakeCore) ResetSetting(_ context.Context, r *connect.Request[corev1.ResetSettingRequest]) (*connect.Response[corev1.ResetSettingResponse], error) {
	if err := f.record("ResetSetting", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	setting := testSetting()
	setting.Source = corev1.SettingSource_SETTING_SOURCE_PLAN
	return connect.NewResponse(&corev1.ResetSettingResponse{Setting: setting}), nil
}
