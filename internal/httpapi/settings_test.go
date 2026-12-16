package httpapi_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestListAndGetSettings(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "GET", path: "/v1/settings?category=sending&limit=5&cursor=c1"})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	req := core.last().msg.(*corev1.ListSettingsRequest)
	assert.Equal(t, "sending", req.GetCategory())
	assert.Equal(t, int32(5), req.GetPage().GetPageSize())
	body := decode(t, recorder)
	assert.Equal(t, "next", body["next_cursor"])
	first := body["data"].([]any)[0].(map[string]any)
	assert.Equal(t, "sending.daily_quota", first["key"])
	assert.Equal(t, "int", first["type"])
	assert.Equal(t, "organization", first["source"])
	assert.Equal(t, "starter", first["plan"])
	assert.InDelta(t, 500, first["value"], 0)
	assert.InDelta(t, 1000, first["range"].(map[string]any)["max"], 0)
	assert.Equal(t, true, first["editable"])

	recorder = do(t, api, reqSpec{method: "GET", path: "/v1/settings/sending.daily_quota"})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	assert.Equal(t, "sending.daily_quota", core.last().msg.(*corev1.GetSettingRequest).GetKey())
}

func TestUpdateAndResetSetting(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "PATCH", path: "/v1/settings/sending.daily_quota", body: `{"value": 250}`})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	update := core.last().msg.(*corev1.UpdateSettingRequest)
	assert.Equal(t, "sending.daily_quota", update.GetKey())
	assert.InDelta(t, 250, update.GetValue().GetNumberValue(), 0)

	recorder = do(t, api, reqSpec{method: "PATCH", path: "/v1/settings/sending.daily_quota", body: `{"value": null}`})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	assert.Equal(t, "sending.daily_quota", core.last().msg.(*corev1.ResetSettingRequest).GetKey())
	assert.Equal(t, "plan", decode(t, recorder)["source"])
}

func TestSettingsRefuseBadRequests(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	cases := map[string]reqSpec{
		"no value":        {method: "PATCH", path: "/v1/settings/sending.daily_quota", body: `{}`},
		"no body":         {method: "PATCH", path: "/v1/settings/sending.daily_quota"},
		"unknown field":   {method: "PATCH", path: "/v1/settings/sending.daily_quota", body: `{"value":1,"force":true}`},
		"bad json value":  {method: "PATCH", path: "/v1/settings/sending.daily_quota", body: `{"value":}`},
		"long key":        {method: "GET", path: "/v1/settings/" + strings.Repeat("k", 80)},
		"long category":   {method: "GET", path: "/v1/settings?category=" + strings.Repeat("c", 80)},
		"limit too large": {method: "GET", path: "/v1/settings?limit=101"},
	}
	for name, spec := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			before := core.callCount()
			recorder := do(t, api, spec)
			require.Equal(t, 400, recorder.Code, recorder.Body.String())
			assert.Equal(t, string(reason.InvalidArgument), decode(t, recorder)["reason"])
			assert.Equal(t, before, core.callCount(), "nothing reaches the core")
		})
	}
}

func TestSettingsNeedAKey(t *testing.T) {
	t.Parallel()
	api, _ := newAPI(t, nil)
	recorder := do(t, api, reqSpec{method: "GET", path: "/v1/settings", noAuth: true})
	assert.Equal(t, 401, recorder.Code)
}

func TestSettingRefusalsKeepTheirReason(t *testing.T) {
	t.Parallel()
	for refusal, status := range map[reason.Reason]int{reason.SettingOutOfRange: 422, reason.SettingNotEditable: 403} {
		t.Run(string(refusal), func(t *testing.T) {
			t.Parallel()
			api, core := newAPI(t, nil)
			core.setFail(reason.NewError(refusal, "the value of sending.daily_quota must be between 1 and 1000", nil))
			recorder := do(t, api, reqSpec{method: "PATCH", path: "/v1/settings/sending.daily_quota", body: `{"value": 5000}`})
			require.Equal(t, status, recorder.Code, recorder.Body.String())
			body := decode(t, recorder)
			assert.Equal(t, string(refusal), body["reason"])
			assert.Contains(t, body["detail"], "between 1 and 1000")
		})
	}
}
