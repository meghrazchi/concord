package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"

	"google.golang.org/protobuf/types/known/structpb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

const maxSettingKeyLen = 64

type settingRangeJSON struct {
	Min       any      `json:"min,omitempty"`
	Max       any      `json:"max,omitempty"`
	Allowed   []string `json:"allowed,omitempty"`
	MaxLength int32    `json:"max_length,omitempty"`
}

type settingJSON struct {
	Key         string           `json:"key"`
	Category    string           `json:"category"`
	Description string           `json:"description"`
	Type        string           `json:"type"`
	Value       any              `json:"value"`
	Source      string           `json:"source"`
	Plan        *string          `json:"plan"`
	Range       settingRangeJSON `json:"range"`
	Editable    bool             `json:"editable"`
	Sensitive   bool             `json:"sensitive"`
}

func toSetting(setting *corev1.Setting) settingJSON {
	valueRange := setting.GetRange()
	return settingJSON{
		Key: setting.GetKey(), Category: setting.GetCategory(), Description: setting.GetDescription(),
		Type: enumName(setting.GetType().String(), "SETTING_TYPE_"), Value: setting.GetValue().AsInterface(),
		Source: enumName(setting.GetSource().String(), "SETTING_SOURCE_"), Plan: nonEmpty(setting.GetPlan()),
		Range: settingRangeJSON{
			Min: valueRange.GetMin().AsInterface(), Max: valueRange.GetMax().AsInterface(),
			Allowed: valueRange.GetAllowed(), MaxLength: valueRange.GetMaxLength(),
		},
		Editable: setting.GetEditable(), Sensitive: setting.GetSensitive(),
	}
}

// settingKey reads and bounds the {key} of the path.
func settingKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := r.PathValue("key")
	if key == "" || len(key) > maxSettingKeyLen || !printableASCII(key) {
		invalid(w, r, "key", "key is not a valid setting key.")
		return "", false
	}
	return key, true
}

// updateSettingRequest is the body of PATCH /v1/settings/{key}; value is
// kept raw to tell an absent value (invalid) from null (reset).
type updateSettingRequest struct {
	Value presentValue `json:"value"`
}

// presentValue remembers that the key was in the body, which a plain
// pointer or RawMessage cannot say for null.
type presentValue struct {
	present bool
	raw     json.RawMessage
}

func (v *presentValue) UnmarshalJSON(data []byte) error {
	v.present = true
	v.raw = append(v.raw[:0], data...)
	return nil
}

// listSettings serves GET /v1/settings?category= (settings:read).
func (a *API) listSettings(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	category := r.URL.Query().Get("category")
	if len(category) > maxSettingKeyLen || !printableASCII(category) {
		invalid(w, r, "category", "category is not a valid setting category.")
		return
	}
	res, ok := call(a, w, r, &corev1.ListSettingsRequest{
		Category: category, Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor},
	}, a.settings.ListSettings)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetSettings(), toSetting), res.GetPage().GetNextPageToken()))
}

// getSetting serves GET /v1/settings/{key} (settings:read).
func (a *API) getSetting(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	key, ok := settingKey(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetSettingRequest{Key: key}, a.settings.GetSetting)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toSetting(res.GetSetting()))
}

// updateSetting serves PATCH /v1/settings/{key} (settings:write): a value
// sets the organization's value, null returns it to the plan or default.
func (a *API) updateSetting(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	key, ok := settingKey(w, r)
	if !ok {
		return
	}
	var in updateSettingRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if !in.Value.present {
		invalid(w, r, "value", "value is required; send null to return to the plan or default value.")
		return
	}
	if bytes.Equal(bytes.TrimSpace(in.Value.raw), []byte("null")) {
		res, called := call(a, w, r, &corev1.ResetSettingRequest{Key: key}, a.settings.ResetSetting)
		if called {
			writeJSON(w, r, http.StatusOK, toSetting(res.GetSetting()))
		}
		return
	}
	var raw any
	if err := json.Unmarshal(in.Value.raw, &raw); err != nil {
		invalid(w, r, "value", "value is not valid JSON.")
		return
	}
	value, err := structpb.NewValue(raw)
	if err != nil {
		invalid(w, r, "value", "value must be a number, string or boolean.")
		return
	}
	res, ok := call(a, w, r, &corev1.UpdateSettingRequest{Key: key, Value: value}, a.settings.UpdateSetting)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toSetting(res.GetSetting()))
}
