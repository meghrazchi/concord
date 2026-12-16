package settings_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/settings"
)

func dailyQuota(t *testing.T) *settings.Setting {
	t.Helper()
	registry, err := settings.Default()
	require.NoError(t, err)
	setting, ok := registry.Lookup(settings.KeyDailyQuota)
	require.True(t, ok)
	return setting
}

// TestResolveOrder is the table of ADR-032's resolution order, one row per
// layer and per refusal rule of the verification list.
func TestResolveOrder(t *testing.T) {
	t.Parallel()
	override := &model.SettingOverride{Key: settings.KeyDailyQuota, Value: "50000", Reason: "launch", Ticket: "SUP-1", CreatedBy: "staff_ada"}
	tests := map[string]struct {
		layers settings.Layers
		value  int64
		source settings.Source
	}{
		"default": {settings.Layers{}, 1000, settings.SourceDefault},
		"platform value replaces the default": {
			settings.Layers{Platform: int64(2000)}, 2000, settings.SourceDefault,
		},
		"plan value beats the platform value": {
			settings.Layers{Platform: int64(2000), Plan: int64(100), PlanName: "tiny"}, 100, settings.SourcePlan,
		},
		"organization value inside the plan range": {
			settings.Layers{Plan: int64(100), PlanName: "tiny", Organization: int64(40)}, 40, settings.SourceOrganization,
		},
		"organization value equal to the plan value": {
			settings.Layers{Plan: int64(100), PlanName: "tiny", Organization: int64(100)}, 100, settings.SourceOrganization,
		},
		"organization value above the plan is ignored": {
			settings.Layers{Plan: int64(100), PlanName: "tiny", Organization: int64(101)}, 100, settings.SourcePlan,
		},
		"organization value below the minimum is ignored": {
			settings.Layers{Plan: int64(100), PlanName: "tiny", Organization: int64(0)}, 100, settings.SourcePlan,
		},
		"override above the plan wins": {
			settings.Layers{Plan: int64(100), PlanName: "tiny", Organization: int64(40), Override: override, OverrideValue: int64(50000)},
			50000, settings.SourceOverride,
		},
		"override beats the organization value below the plan": {
			settings.Layers{Plan: int64(100), Organization: int64(40), Override: override, OverrideValue: int64(10)}, 10, settings.SourceOverride,
		},
		"override outside the setting's own range is ignored": {
			settings.Layers{Plan: int64(100), Override: override, OverrideValue: int64(1_000_000_000)}, 100, settings.SourcePlan,
		},
		"platform value outside the range is ignored": {
			settings.Layers{Platform: int64(-5)}, 1000, settings.SourceDefault,
		},
	}
	setting := dailyQuota(t)
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := settings.Resolve(setting, tc.layers)
			assert.Equal(t, tc.value, got.Value)
			assert.Equal(t, tc.source, got.Source)
			assert.Equal(t, tc.layers.PlanName, got.PlanName)
			if tc.source == settings.SourceOverride {
				assert.Same(t, override, got.Override)
			} else {
				assert.Nil(t, got.Override)
			}
		})
	}
}

func TestResolveRangeFollowsThePlan(t *testing.T) {
	t.Parallel()
	setting := dailyQuota(t)
	got := settings.Resolve(setting, settings.Layers{Plan: int64(100)})
	assert.Equal(t, int64(100), got.OrgRange.Max, "an organization may lower its limit, never raise it above the plan")
	assert.Equal(t, int64(1), got.OrgRange.Min)
	assert.Equal(t, int64(100_000_000), settings.Resolve(setting, settings.Layers{}).OrgRange.Max, "without a plan value the whole range")
}

// A plan-scoped setting ignores an organization value that somehow exists.
func TestResolveIgnoresOrganizationValuesOfPlanScopedSettings(t *testing.T) {
	t.Parallel()
	registry, err := settings.Default()
	require.NoError(t, err)
	mailboxes, _ := registry.Lookup(settings.KeyMailboxCount)
	got := settings.Resolve(mailboxes, settings.Layers{Plan: int64(1), Organization: int64(1)})
	assert.Equal(t, settings.SourcePlan, got.Source)
}
