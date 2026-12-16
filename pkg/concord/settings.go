package concord

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"net/url"
)

// SettingRange is what an organization may choose for a setting.
type SettingRange struct {
	// Min and Max bound a number or a duration (text); the plan's value caps Max.
	Min any `json:"min,omitempty"`
	Max any `json:"max,omitempty"`
	// Allowed lists the values of an enum.
	Allowed []string `json:"allowed,omitempty"`
	// MaxLength is the longest text of a string.
	MaxLength int `json:"max_length,omitempty"`
}

// Setting is one setting of the organization with its effective value.
type Setting struct {
	// Key is the dotted key, for example "sending.daily_quota".
	Key         string `json:"key"`
	Category    string `json:"category"`
	Description string `json:"description"`
	// Type is int, bool, duration, enum or string.
	Type string `json:"type"`
	// Value is the effective value: a number, a boolean or text.
	Value any `json:"value"`
	// Source is the layer the value comes from: default, plan, organization or override.
	Source string `json:"source"`
	// Plan is the organization's plan when the plan sets this setting.
	Plan  string       `json:"plan,omitempty"`
	Range SettingRange `json:"range"`
	// Editable is false while staff override the value or when organizations may not change it.
	Editable bool `json:"editable"`
	// Sensitive settings need confirmation when an agent changes them.
	Sensitive bool `json:"sensitive"`
}

type updateSettingRequest struct {
	Value any `json:"value"`
}

// ListSettings returns one page of the organization's settings in key order
// (GET /v1/settings). Pass a category such as "sending" to keep one.
func (c *Client) ListSettings(ctx context.Context, category string, o *ListOptions) (*Page[Setting], error) {
	query := o.values()
	if query == nil {
		query = url.Values{}
	}
	if category != "" {
		query.Set("category", category)
	}
	return getPage[Setting](ctx, c, "/v1/settings", query)
}

// Settings iterates over all of the organization's settings.
func (c *Client) Settings(ctx context.Context, category string, o *ListOptions) iter.Seq2[Setting, error] {
	var base ListOptions
	if o != nil {
		base = *o
	}
	return paginate(&base, func(lo *ListOptions) (*Page[Setting], error) { return c.ListSettings(ctx, category, lo) })
}

// GetSetting returns one setting (GET /v1/settings/{key}).
func (c *Client) GetSetting(ctx context.Context, key string) (*Setting, error) {
	return c.sendSetting(ctx, http.MethodGet, key, nil)
}

// UpdateSetting sets the organization's value of a setting (PATCH
// /v1/settings/{key}); value is a number, a boolean or text of the setting's
// type. It needs settings:write. A value outside the range is refused with
// ErrSettingOutOfRange, and a setting that staff overrode with
// ErrSettingNotEditable.
func (c *Client) UpdateSetting(ctx context.Context, key string, value any) (*Setting, error) {
	if value == nil {
		return nil, errors.New("concord: a setting value is required; use ResetSetting to remove the organization's value")
	}
	return c.sendSetting(ctx, http.MethodPatch, key, &updateSettingRequest{Value: value})
}

// ResetSetting removes the organization's value, so the plan's value or the
// default applies again (PATCH /v1/settings/{key} with a null value).
func (c *Client) ResetSetting(ctx context.Context, key string) (*Setting, error) {
	return c.sendSetting(ctx, http.MethodPatch, key, &updateSettingRequest{})
}

func (c *Client) sendSetting(ctx context.Context, method, key string, body any) (*Setting, error) {
	if err := requireID("setting key", key); err != nil {
		return nil, err
	}
	var out Setting
	if err := c.do(ctx, method, "/v1/settings/"+esc(key), nil, body, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}
