package settings

import (
	"github.com/meghrazchi/concord/internal/core/model"
)

// Layers are the values each layer holds for one setting, parsed to its
// type; a nil value means the layer holds none.
type Layers struct {
	// Platform is the value staff set for every organization.
	Platform any
	// Plan is the plan's value, and PlanName the plan's name (empty for an
	// organization without a plan).
	Plan     any
	PlanName string
	// Organization is the organization's own value.
	Organization any
	// Override is the staff override in force (not expired), nil when none.
	Override *model.SettingOverride
	// OverrideValue is Override's value, parsed.
	OverrideValue any
}

// Effective is a resolved setting: the value an organization gets and where
// it came from.
type Effective struct {
	// Setting is the catalog entry.
	Setting *Setting
	// Value is the effective value, parsed to the setting's type.
	Value any
	// Source is the layer the value came from.
	Source Source
	// PlanName is the plan that governs the organization; empty without one.
	PlanName string
	// OrgRange is what the organization may choose from.
	OrgRange Range
	// Override is the staff override in force, or nil.
	Override *model.SettingOverride
}

// Resolve applies ADR-032 point 2 to one setting: the platform default, then
// the plan's value, then the organization's own value while it is inside the
// range the plan allows, then a staff override. A value of a layer that is
// not valid for the setting (a platform value left over from a registry
// change, an organization value above a plan that shrank) is ignored, never
// applied.
func Resolve(setting *Setting, layers Layers) Effective {
	effective := Effective{
		Setting: setting, Value: setting.Default, Source: SourceDefault, PlanName: layers.PlanName,
		OrgRange: setting.OrgRange(layers.Plan),
	}
	if layers.Platform != nil && setting.Contains(setting.FullRange(), layers.Platform) {
		effective.Value = layers.Platform
	}
	if layers.Plan != nil {
		effective.Value, effective.Source = layers.Plan, SourcePlan
	}
	if layers.Organization != nil && setting.OrgEditable() && setting.Contains(effective.OrgRange, layers.Organization) {
		effective.Value, effective.Source = layers.Organization, SourceOrganization
	}
	if layers.Override != nil && layers.OverrideValue != nil && setting.Contains(setting.FullRange(), layers.OverrideValue) {
		effective.Value, effective.Source, effective.Override = layers.OverrideValue, SourceOverride, layers.Override
	}
	return effective
}
