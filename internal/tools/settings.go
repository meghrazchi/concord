package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"google.golang.org/protobuf/types/known/structpb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

// The settings tools let an agent read and change the organization's own
// settings within the range its plan allows (ADR-032, docs/MCP_AND_TOOLS.md).
// Staff overrides and platform values are not tools: they are staff actions
// of concordctl and the console, and there is no staff MCP server yet.

// Scopes of the settings tools.
const (
	// ScopeSettingsRead is the scope of settings.list and settings.get.
	ScopeSettingsRead = "settings:read"
	// ScopeSettingsWrite is the scope of settings.update.
	ScopeSettingsWrite = "settings:write"
)

type settingRangeOut struct {
	Min       any      `json:"min,omitempty"`
	Max       any      `json:"max,omitempty"`
	Allowed   []string `json:"allowed,omitempty"`
	MaxLength int32    `json:"max_length,omitempty"`
}

type settingOut struct {
	Key         string          `json:"key"`
	Category    string          `json:"category"`
	Description string          `json:"description"`
	Type        string          `json:"type"`
	Value       any             `json:"value"`
	Source      string          `json:"source"`
	Plan        string          `json:"plan,omitempty"`
	Range       settingRangeOut `json:"range"`
	Editable    bool            `json:"editable"`
	Sensitive   bool            `json:"sensitive"`
}

func toSettingOut(setting *corev1.Setting) settingOut {
	valueRange := setting.GetRange()
	value := setting.GetValue().AsInterface()
	if text, isText := value.(string); isText {
		// A string value is written by people and agents: keep it plain and bounded.
		value = SanitizeText(text, MaxUntrustedChars)
	}
	return settingOut{
		Key: setting.GetKey(), Category: setting.GetCategory(), Description: setting.GetDescription(),
		Type: enumName(setting.GetType().String(), "SETTING_TYPE_"), Value: value,
		Source: enumName(setting.GetSource().String(), "SETTING_SOURCE_"), Plan: setting.GetPlan(),
		Range: settingRangeOut{
			Min: valueRange.GetMin().AsInterface(), Max: valueRange.GetMax().AsInterface(),
			Allowed: valueRange.GetAllowed(), MaxLength: valueRange.GetMaxLength(),
		},
		Editable: setting.GetEditable(), Sensitive: setting.GetSensitive(),
	}
}

type settingOutput struct {
	Setting settingOut `json:"setting"`
}

type settingsOutput struct {
	Settings   []settingOut `json:"settings"`
	NextCursor string       `json:"next_cursor,omitempty"`
}

type updateSettingInput struct {
	Key     string `json:"key"`
	Value   string `json:"value"`
	Reset   bool   `json:"reset"`
	Confirm bool   `json:"confirm"`
}

func settingsList(client corev1connect.SettingsServiceClient) Tool {
	return Tool{
		Name:  "settings.list",
		Title: "List the organization's settings",
		Description: "Lists the settings of your organization with the value in force and where it comes from " +
			"(default, plan, organization or override), the range you may choose from and whether the setting " +
			"can be changed now. Pass category (for example sending) to keep one. Pass next_cursor back as " +
			"cursor for the next page. Read-only.",
		Scope:        ScopeSettingsRead,
		Risk:         RiskRead,
		InputSchema:  mustSchema("settings.list.input"),
		OutputSchema: mustSchema("settings.list.output"),
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in struct {
				Category string `json:"category"`
				Limit    int32  `json:"limit"`
				Cursor   string `json:"cursor"`
			}
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			resp, err := client.ListSettings(ctx, coreRequest(call, &corev1.ListSettingsRequest{
				Category: in.Category, Page: &corev1.PageRequest{PageSize: in.Limit, PageToken: in.Cursor},
			}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			out := settingsOutput{Settings: []settingOut{}, NextCursor: resp.Msg.GetPage().GetNextPageToken()}
			for _, setting := range resp.Msg.GetSettings() {
				out.Settings = append(out.Settings, toSettingOut(setting))
			}
			return out, nil
		},
	}
}

func settingsGet(client corev1connect.SettingsServiceClient) Tool {
	return Tool{
		Name:  "settings.get",
		Title: "Get one setting",
		Description: "Returns one setting of your organization by its key (for example sending.daily_quota): the " +
			"value in force, its source, the range you may choose from and whether it can be changed now. " +
			"Read-only. Fails with NOT_FOUND for a key that does not exist.",
		Scope:        ScopeSettingsRead,
		Risk:         RiskRead,
		InputSchema:  mustSchema("settings.get.input"),
		OutputSchema: mustSchema("settings.get.output"),
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in struct {
				Key string `json:"key"`
			}
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			resp, err := client.GetSetting(ctx, coreRequest(call, &corev1.GetSettingRequest{Key: in.Key}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			return settingOutput{Setting: toSettingOut(resp.Msg.GetSetting())}, nil
		},
	}
}

// updateSettingValidate needs exactly one of value and reset, which the
// input schema cannot say.
func updateSettingValidate(input json.RawMessage) error {
	var in updateSettingInput
	if err := json.Unmarshal(input, &in); err != nil {
		return NewToolError(ReasonInvalidArgument, "The tool input must be a JSON object.")
	}
	if in.Reset == (in.Value != "") {
		return NewToolError(ReasonInvalidArgument, "Give either value (to set it) or reset true (to return to the plan or default value), not both and not neither.")
	}
	return nil
}

// updateSettingConfirmation always asks a human: a setting changes how the
// whole organization sends mail, and the sensitive ones change its limits.
func updateSettingConfirmation(input json.RawMessage) string {
	var in updateSettingInput
	if err := json.Unmarshal(input, &in); err != nil {
		return "Change this organization setting now?"
	}
	if in.Reset {
		return fmt.Sprintf("Reset the setting %s to the plan's value or the default?", truncate(in.Key, 64))
	}
	return fmt.Sprintf("Set %s to %s for this organization?", truncate(in.Key, 64), truncate(in.Value, 80))
}

func settingsUpdate(client corev1connect.SettingsServiceClient) Tool {
	return Tool{
		Name:  "settings.update",
		Title: "Change a setting of the organization",
		Description: "Sets the organization's own value of a setting, or with reset true removes it so the plan's " +
			"value or the default applies again. The value must be of the setting's type and inside the range " +
			"settings.get shows; the plan's value caps limits, so you cannot raise a limit above your plan. " +
			"Every change is audited and needs the user's confirmation, because settings such as the daily " +
			"quota change how much the organization may send. Fails with SETTING_OUT_OF_RANGE for a value " +
			"outside the range (the message names the range) and SETTING_NOT_EDITABLE for a setting staff " +
			"overrode or that organizations may not change.",
		Scope:        ScopeSettingsWrite,
		Risk:         RiskWrite,
		InputSchema:  mustSchema("settings.update.input"),
		OutputSchema: mustSchema("settings.update.output"),
		Validate:     updateSettingValidate,
		Confirmation: updateSettingConfirmation,
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in updateSettingInput
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			if in.Reset {
				resp, err := client.ResetSetting(ctx, coreRequest(call, &corev1.ResetSettingRequest{Key: in.Key, RequestId: call.RequestID}))
				if err != nil {
					return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
				}
				return settingOutput{Setting: toSettingOut(resp.Msg.GetSetting())}, nil
			}
			value := parseSettingText(in.Value)
			resp, err := client.UpdateSetting(ctx, coreRequest(call, &corev1.UpdateSettingRequest{Key: in.Key, Value: value, RequestId: call.RequestID}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			return settingOutput{Setting: toSettingOut(resp.Msg.GetSetting())}, nil
		},
	}
}

// parseSettingText turns the text of the value argument into the JSON value
// the core checks against the setting's type: a number or a boolean when the
// text is one, otherwise the text itself (durations, enums and strings).
func parseSettingText(text string) *structpb.Value {
	var parsed any
	if err := json.Unmarshal([]byte(text), &parsed); err == nil {
		switch typed := parsed.(type) {
		case float64:
			return structpb.NewNumberValue(typed)
		case bool:
			return structpb.NewBoolValue(typed)
		}
	}
	return structpb.NewStringValue(text)
}
