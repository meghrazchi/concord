package settings_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func effective(t *testing.T, fix *fixture, org model.Organization, key string) settings.Effective {
	t.Helper()
	got, err := fix.svc.Effective(t.Context(), org, key)
	require.NoError(t, err)
	return got
}

func requireRejection(t *testing.T, err error, want reason.Reason) *model.RejectionError {
	t.Helper()
	rejection := new(model.RejectionError)
	require.ErrorAs(t, err, &rejection)
	require.Equal(t, want, rejection.Reason)
	return rejection
}

// TestEffectiveFollowsEachLayerOfTheVerificationList walks one organization
// through every row of ADR-032's verification list in order.
func TestEffectiveFollowsEachLayerOfTheVerificationList(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	owner := fix.owner(fix.org)

	got := effective(t, fix, fix.org, settings.KeyDailyQuota)
	assert.Equal(t, int64(100), got.Value, "the plan's value")
	assert.Equal(t, settings.SourcePlan, got.Source)
	assert.Equal(t, "tiny", got.PlanName)

	view, err := fix.svc.Update(ctx, owner, settings.UpdateInput{Key: settings.KeyDailyQuota, Value: float64(40)})
	require.NoError(t, err)
	assert.Equal(t, int64(40), view.Value, "the organization's own value inside the plan range")
	assert.Equal(t, settings.SourceOrganization, view.Source)
	assert.True(t, view.Editable)

	_, err = fix.svc.Update(ctx, owner, settings.UpdateInput{Key: settings.KeyDailyQuota, Value: float64(101)})
	rejection := requireRejection(t, err, reason.SettingOutOfRange)
	assert.Equal(t, "100", rejection.Metadata["max"], "the details carry the range")
	assert.Equal(t, "1", rejection.Metadata["min"])
	assert.Equal(t, int64(40), effective(t, fix, fix.org, settings.KeyDailyQuota).Value, "a refused value changes nothing")

	override, err := fix.svc.SetOverride(ctx, fix.admin, settings.OverrideInput{
		OrgID: fix.org.ID, Key: settings.KeyDailyQuota, Value: float64(50000), Reason: "launch week", Ticket: "SUP-7",
		ExpiresAt: epoch.Add(48 * time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(t, int64(50000), override.Value, "an override may exceed the plan")
	assert.Equal(t, settings.SourceOverride, override.Source)
	assert.Equal(t, int64(50000), effective(t, fix, fix.org, settings.KeyDailyQuota).Value)

	fix.clock.Advance(47 * time.Hour)
	assert.Equal(t, settings.SourceOverride, effective(t, fix, fix.org, settings.KeyDailyQuota).Source, "still in force before its expiry")
	fix.clock.Advance(2 * time.Hour)
	after := effective(t, fix, fix.org, settings.KeyDailyQuota)
	assert.Equal(t, settings.SourceOrganization, after.Source, "after its expiry the override is ignored")
	assert.Equal(t, int64(40), after.Value)
}

func TestStaffOverrideReplacesAndClears(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	input := settings.OverrideInput{OrgID: fix.org.ID, Key: settings.KeyDailyQuota, Value: int64(900), Reason: "r", Ticket: "SUP-1"}
	_, err := fix.svc.SetOverride(ctx, fix.admin, input)
	require.NoError(t, err)
	input.Value = int64(1200)
	view, err := fix.svc.SetOverride(ctx, fix.admin, input)
	require.NoError(t, err)
	assert.Equal(t, int64(1200), view.Value, "a second override replaces the first")
	require.NotNil(t, view.StoredOverride)
	assert.Equal(t, "SUP-1", view.StoredOverride.Ticket)
	assert.Equal(t, "staff_ada", view.StoredOverride.CreatedBy)
	assert.False(t, view.Expired)

	cleared, err := fix.svc.ClearOverride(ctx, fix.admin, fix.org.ID, settings.KeyDailyQuota, "done", "SUP-1", "req-2")
	require.NoError(t, err)
	assert.Equal(t, settings.SourcePlan, cleared.Source, "the value falls back to the next layer")
	assert.Nil(t, cleared.StoredOverride)
	assert.Equal(t, int64(100), effective(t, fix, fix.org, settings.KeyDailyQuota).Value)

	again, err := fix.svc.ClearOverride(ctx, fix.admin, fix.org.ID, settings.KeyDailyQuota, "done", "SUP-1", "")
	require.NoError(t, err, "clearing nothing is not an error")
	assert.Equal(t, settings.SourcePlan, again.Source)
}

func TestStaffViewShowsExpiredOverrides(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.svc.SetOverride(t.Context(), fix.admin, settings.OverrideInput{
		OrgID: fix.org.ID, Key: settings.KeyDailyQuota, Value: int64(900), Reason: "r", Ticket: "SUP-1", ExpiresAt: epoch.Add(time.Hour),
	})
	require.NoError(t, err)
	fix.clock.Advance(2 * time.Hour)
	views, err := fix.svc.StaffSettings(t.Context(), fix.admin, fix.org.ID, settings.KeyDailyQuota)
	require.NoError(t, err)
	require.Len(t, views, 1)
	assert.True(t, views[0].Expired)
	require.NotNil(t, views[0].StoredOverride)
	assert.Equal(t, settings.SourcePlan, views[0].Source)
	assert.Nil(t, views[0].Override, "an expired override does not apply")
}

func TestStaffSettingsListsEverySettingIncludingHiddenOnes(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	views, err := fix.svc.StaffSettings(t.Context(), settings.Staff{ID: "staff_sam", Role: settings.StaffSupport}, fix.org.ID, "")
	require.NoError(t, err, "every staff role may read")
	assert.Len(t, views, len(fix.svc.Registry().Keys()))
	_, err = fix.svc.StaffSettings(t.Context(), fix.admin, fix.org.ID, "no.such_key")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = fix.svc.StaffSettings(t.Context(), fix.admin, model.NewOrgID(uuid7(t)), "")
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestSettingsOfOneOrganizationNeverReachAnother(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	_, err := fix.svc.Update(ctx, fix.owner(fix.org), settings.UpdateInput{Key: settings.KeyDailyQuota, Value: int64(10)})
	require.NoError(t, err)
	_, err = fix.svc.SetOverride(ctx, fix.admin, settings.OverrideInput{
		OrgID: fix.org.ID, Key: settings.KeyMCPHourlyBudget, Value: int64(900), Reason: "r", Ticket: "SUP-1",
	})
	require.NoError(t, err)

	assert.Equal(t, int64(100), effective(t, fix, fix.other, settings.KeyDailyQuota).Value)
	assert.Equal(t, int64(10), effective(t, fix, fix.other, settings.KeyMCPHourlyBudget).Value)
	assert.Empty(t, fix.audit(t, fix.other), "the other organization's audit log is untouched")
}

func TestPlanChangeRecomputesLimitsAndKeepsOverrides(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	_, err := fix.svc.SetOverride(ctx, fix.admin, settings.OverrideInput{
		OrgID: fix.org.ID, Key: settings.KeyMCPHourlyBudget, Value: int64(900), Reason: "r", Ticket: "SUP-1",
	})
	require.NoError(t, err)
	org := fix.org
	fix.setPlan(t, &org, "roomy")
	assert.Equal(t, int64(5000), effective(t, fix, org, settings.KeyDailyQuota).Value, "the new plan's limit applies at once")
	assert.Equal(t, int64(900), effective(t, fix, org, settings.KeyMCPHourlyBudget).Value, "the override is kept")
}

func TestOrganizationValueAboveAShrunkPlanIsIgnored(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	org := fix.org
	fix.setPlan(t, &org, "roomy")
	_, err := fix.svc.Update(t.Context(), fix.owner(org), settings.UpdateInput{Key: settings.KeyDailyQuota, Value: int64(3000)})
	require.NoError(t, err)
	assert.Equal(t, int64(3000), effective(t, fix, org, settings.KeyDailyQuota).Value)
	fix.setPlan(t, &org, "tiny")
	got := effective(t, fix, org, settings.KeyDailyQuota)
	assert.Equal(t, int64(100), got.Value, "a stored value above the new plan never applies")
	assert.Equal(t, settings.SourcePlan, got.Source)
}

// An organization without a plan keeps its own daily quota, and the MCP
// budget the environment configures (the behavior before the catalog).
func TestOrganizationWithoutAPlanKeepsItsLegacyLimits(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	for name, planName := range map[string]string{"no plan": "", "plan the catalog no longer knows": "retired"} {
		org := fix.newOrg(t, "legacy-"+planName+"x", planName)
		quota := effective(t, fix, org, settings.KeyDailyQuota)
		assert.Equal(t, int64(2000), quota.Value, name)
		assert.Equal(t, settings.SourcePlan, quota.Source, name)
		assert.Empty(t, quota.PlanName, name)
		assert.Equal(t, int64(77), effective(t, fix, org, settings.KeyMCPHourlyBudget).Value, name)
		assert.Equal(t, int64(1<<30), effective(t, fix, org, settings.KeyMailboxStorageBytes).Value, "the platform default where nothing else is known")
	}
}

func TestOrganizationWithoutAPlanAndNoCatalogStillResolves(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, func(d *settings.Deps) { d.Plans, d.UnplannedDefaults = nil, nil })
	got := effective(t, fix, fix.org, settings.KeyDailyQuota)
	assert.Equal(t, int64(2000), got.Value, "its own DailySendQuota")
	assert.Equal(t, int64(50), effective(t, fix, fix.org, settings.KeyMCPHourlyBudget).Value, "the catalog default")
}

func TestUnplannedOrganizationWithZeroQuotaFallsToTheDefault(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	org := fix.org
	org.Plan, org.DailySendQuota = "", 0
	assert.Equal(t, int64(1000), effective(t, fix, org, settings.KeyDailyQuota).Value)
}

func TestPlatformValuesReplaceTheDefaultButNotThePlan(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	value, err := fix.svc.SetPlatform(ctx, fix.admin, settings.KeyMailboxCount, float64(7))
	require.NoError(t, err)
	assert.True(t, value.Set)
	assert.Equal(t, int64(7), value.Value)
	assert.Equal(t, int64(1), effective(t, fix, fix.org, settings.KeyMailboxCount).Value, "the plan still wins over the platform value")

	unplanned := fix.newOrg(t, "unplanned", "")
	got := effective(t, fix, unplanned, settings.KeyMailboxCount)
	assert.Equal(t, int64(7), got.Value, "the platform value is the default of an organization with no plan")
	assert.Equal(t, settings.SourceDefault, got.Source)

	cleared, err := fix.svc.SetPlatform(ctx, fix.admin, settings.KeyMailboxCount, nil)
	require.NoError(t, err)
	assert.False(t, cleared.Set)
	assert.Equal(t, int64(1), cleared.Value, "the catalog default again")
	assert.Equal(t, int64(1), effective(t, fix, unplanned, settings.KeyMailboxCount).Value)
}

func TestPlatformValueRules(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	_, err := fix.svc.SetPlatform(ctx, fix.admin, settings.KeyMailboxCount, float64(0))
	requireRejection(t, err, reason.SettingOutOfRange)
	_, err = fix.svc.SetPlatform(ctx, fix.admin, settings.KeyMailboxCount, "many")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fix.svc.SetPlatform(ctx, fix.admin, "no.such_key", float64(1))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = fix.svc.SetPlatform(ctx, settings.Staff{ID: "staff_sam", Role: settings.StaffSupport}, settings.KeyMailboxCount, float64(2))
	require.ErrorIs(t, err, model.ErrPermissionDenied, "only the staff roles the setting names")
	_, err = fix.svc.SetPlatform(ctx, settings.Staff{ID: "staff_sam", Role: "root"}, settings.KeyMailboxCount, float64(2))
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = fix.svc.SetPlatform(ctx, settings.Staff{ID: "not valid!", Role: settings.StaffAdmin}, settings.KeyMailboxCount, float64(2))
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestOverrideRules(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	base := settings.OverrideInput{OrgID: fix.org.ID, Key: settings.KeyDailyQuota, Value: int64(900), Reason: "r", Ticket: "SUP-1"}
	tests := map[string]struct {
		mutate func(*settings.OverrideInput)
		staff  settings.Staff
		is     error
		reason reason.Reason
	}{
		"no reason":            {func(i *settings.OverrideInput) { i.Reason = "" }, fix.admin, model.ErrInvalid, ""},
		"no ticket":            {func(i *settings.OverrideInput) { i.Ticket = "" }, fix.admin, model.ErrInvalid, ""},
		"bad ticket":           {func(i *settings.OverrideInput) { i.Ticket = "has spaces" }, fix.admin, model.ErrInvalid, ""},
		"wrong type":           {func(i *settings.OverrideInput) { i.Value = "lots" }, fix.admin, model.ErrInvalid, ""},
		"above the range":      {func(i *settings.OverrideInput) { i.Value = int64(100_000_001) }, fix.admin, nil, reason.SettingOutOfRange},
		"below the range":      {func(i *settings.OverrideInput) { i.Value = int64(0) }, fix.admin, nil, reason.SettingOutOfRange},
		"expired already":      {func(i *settings.OverrideInput) { i.ExpiresAt = epoch.Add(-time.Minute) }, fix.admin, model.ErrInvalid, ""},
		"too far ahead":        {func(i *settings.OverrideInput) { i.ExpiresAt = epoch.Add(400 * 24 * time.Hour) }, fix.admin, model.ErrInvalid, ""},
		"unknown key":          {func(i *settings.OverrideInput) { i.Key = "no.such_key" }, fix.admin, model.ErrNotFound, ""},
		"unknown org":          {func(i *settings.OverrideInput) { i.OrgID = model.NewOrgID(uuid7(t)) }, fix.admin, model.ErrNotFound, ""},
		"support is read only": {func(*settings.OverrideInput) {}, settings.Staff{ID: "staff_sam", Role: settings.StaffSupport}, model.ErrPermissionDenied, ""},
		"bad staff id":         {func(*settings.OverrideInput) {}, settings.Staff{ID: "", Role: settings.StaffAdmin}, model.ErrInvalid, ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			input := base
			tc.mutate(&input)
			_, err := fix.svc.SetOverride(ctx, tc.staff, input)
			require.Error(t, err)
			if tc.is != nil {
				require.ErrorIs(t, err, tc.is)
			} else {
				requireRejection(t, err, tc.reason)
			}
		})
	}
	assert.Empty(t, fix.audit(t, fix.org), "a refused override writes no audit event")
	assert.Equal(t, settings.SourcePlan, effective(t, fix, fix.org, settings.KeyDailyQuota).Source)

	_, err := fix.svc.ClearOverride(ctx, fix.admin, fix.org.ID, settings.KeyDailyQuota, "", "SUP-1", "")
	require.ErrorIs(t, err, model.ErrInvalid, "clearing needs a reason too")
	_, err = fix.svc.ClearOverride(ctx, fix.admin, fix.org.ID, settings.KeyDailyQuota, "r", "", "")
	require.ErrorIs(t, err, model.ErrInvalid, "and a ticket")
	_, err = fix.svc.ClearOverride(ctx, settings.Staff{ID: "staff_sam", Role: settings.StaffSupport}, fix.org.ID, settings.KeyDailyQuota, "r", "SUP-1", "")
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = fix.svc.ClearOverride(ctx, fix.admin, model.NewOrgID(uuid7(t)), settings.KeyDailyQuota, "r", "SUP-1", "")
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestOverridingAPlatformScopedSettingIsInvalid(t *testing.T) {
	t.Parallel()
	registry, err := settings.NewRegistry(settings.Setting{
		Key: "mail.flag", Category: "mail", Description: "A flag.", Type: settings.TypeBool, Default: false,
		Scope: settings.ScopePlatform, StaffRoles: []settings.StaffRole{settings.StaffAdmin}, VisibleToOrg: true,
	})
	require.NoError(t, err)
	fix := newFixture(t, func(d *settings.Deps) { d.Registry = registry })
	_, err = fix.svc.SetOverride(t.Context(), fix.admin, settings.OverrideInput{
		OrgID: fix.org.ID, Key: "mail.flag", Value: true, Reason: "r", Ticket: "SUP-1",
	})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fix.svc.Update(t.Context(), fix.owner(fix.org), settings.UpdateInput{Key: "mail.flag", Value: true})
	rejection := requireRejection(t, err, reason.SettingNotEditable)
	assert.Equal(t, "default", rejection.Metadata["source"])
	got, err := fix.svc.SetPlatform(t.Context(), fix.admin, "mail.flag", true)
	require.NoError(t, err)
	assert.Equal(t, true, got.Value)
	assert.Equal(t, true, effective(t, fix, fix.org, "mail.flag").Value, "a platform-scoped setting follows the platform value")
}

func TestOrganizationUpdateRules(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	owner := fix.owner(fix.org)

	_, err := fix.svc.Update(ctx, principal(fix.org, model.ScopeSettingsRead), settings.UpdateInput{Key: settings.KeyDailyQuota, Value: int64(5)})
	require.ErrorIs(t, err, model.ErrPermissionDenied, "settings:write is required")
	_, err = fix.svc.Update(ctx, model.Principal{Scopes: []model.Scope{model.ScopeSettingsWrite}}, settings.UpdateInput{Key: settings.KeyDailyQuota, Value: int64(5)})
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = fix.svc.Update(ctx, owner, settings.UpdateInput{Key: "no.such_key", Value: int64(5)})
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = fix.svc.Update(ctx, owner, settings.UpdateInput{Key: settings.KeyDailyQuota, Value: "five"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fix.svc.Update(ctx, owner, settings.UpdateInput{Key: settings.KeyDailyQuota, Value: float64(0)})
	requireRejection(t, err, reason.SettingOutOfRange)

	_, err = fix.svc.Update(ctx, owner, settings.UpdateInput{Key: settings.KeyMailboxCount, Value: int64(2)})
	rejection := requireRejection(t, err, reason.SettingNotEditable)
	assert.Equal(t, "plan", rejection.Metadata["source"], "the details carry the source")

	_, err = fix.svc.SetOverride(ctx, fix.admin, settings.OverrideInput{
		OrgID: fix.org.ID, Key: settings.KeyDailyQuota, Value: int64(900), Reason: "r", Ticket: "SUP-1",
	})
	require.NoError(t, err)
	_, err = fix.svc.Update(ctx, owner, settings.UpdateInput{Key: settings.KeyDailyQuota, Value: int64(5)})
	rejection = requireRejection(t, err, reason.SettingNotEditable)
	assert.Equal(t, "override", rejection.Metadata["source"], "an override in force locks the setting")
	_, err = fix.svc.Update(ctx, owner, settings.UpdateInput{Key: settings.KeyDailyQuota})
	requireRejection(t, err, reason.SettingNotEditable)
}

func TestOrganizationResetReturnsToThePlanValueAndIsAudited(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	owner := fix.owner(fix.org)
	_, err := fix.svc.Update(ctx, owner, settings.UpdateInput{Key: settings.KeyDailyQuota, Value: int64(10), RequestID: "req-1"})
	require.NoError(t, err)
	fix.clock.Advance(time.Second)
	view, err := fix.svc.Update(ctx, owner, settings.UpdateInput{Key: settings.KeyDailyQuota, RequestID: "req-2"})
	require.NoError(t, err)
	assert.Equal(t, int64(100), view.Value)
	assert.Equal(t, settings.SourcePlan, view.Source)

	_, err = fix.svc.Update(ctx, owner, settings.UpdateInput{Key: settings.KeyDailyQuota})
	require.NoError(t, err, "resetting a value that is not set changes nothing")

	events := fix.audit(t, fix.org)
	require.Len(t, events, 2, "one event for the change and one for the reset, none for the no-op")
	assert.Equal(t, settings.ActionResetPrefix+settings.KeyDailyQuota, events[0].Action)
	assert.Equal(t, settings.ActionUpdatePrefix+settings.KeyDailyQuota, events[1].Action)
	assert.Equal(t, model.ActorCredential, events[1].ActorType)
	assert.Equal(t, "req-1", events[1].RequestID)
}

func TestStaffChangesAreAuditedWithTheStaffActor(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	_, err := fix.svc.SetOverride(ctx, fix.admin, settings.OverrideInput{
		OrgID: fix.org.ID, Key: settings.KeyDailyQuota, Value: int64(900), Reason: "r", Ticket: "SUP-1", RequestID: "req-9",
	})
	require.NoError(t, err)
	fix.clock.Advance(time.Second)
	_, err = fix.svc.ClearOverride(ctx, fix.admin, fix.org.ID, settings.KeyDailyQuota, "r", "SUP-1", "req-10")
	require.NoError(t, err)

	events := fix.audit(t, fix.org)
	require.Len(t, events, 2)
	for _, event := range events {
		assert.Equal(t, model.ActorStaff, event.ActorType, "the organization sees staff actions with actor_type staff")
		assert.Equal(t, "staff_ada", event.ActorID)
	}
	assert.Equal(t, settings.ActionOverrideClearPrefix+settings.KeyDailyQuota, events[0].Action)
	assert.Equal(t, settings.ActionOverrideSetPrefix+settings.KeyDailyQuota, events[1].Action)
	assert.Equal(t, "req-9", events[1].RequestID)
}

func TestListAndGetShowOnlyVisibleSettings(t *testing.T) {
	t.Parallel()
	hidden, err := settings.NewRegistry(
		settings.Setting{
			Key: "sending.visible_one", Category: "sending", Description: "Seen.", Type: settings.TypeInt, Default: int64(5), Min: int64(1), Max: int64(9),
			Scope: settings.ScopeOrganization, OrgRoles: []model.Role{model.RoleOwner}, StaffRoles: []settings.StaffRole{settings.StaffAdmin}, VisibleToOrg: true,
		},
		settings.Setting{
			Key: "sending.secret_one", Category: "sending", Description: "Hidden.", Type: settings.TypeInt, Default: int64(5), Min: int64(1), Max: int64(9),
			Scope: settings.ScopePlatform, StaffRoles: []settings.StaffRole{settings.StaffAdmin},
		},
		settings.Setting{
			Key: "mail.tone", Category: "mail", Description: "A tone.", Type: settings.TypeEnum, Default: "plain", Allowed: []string{"plain", "rich"},
			Scope: settings.ScopeOrganization, OrgRoles: []model.Role{model.RoleOwner}, StaffRoles: []settings.StaffRole{settings.StaffAdmin}, VisibleToOrg: true,
		},
	)
	require.NoError(t, err)
	fix := newFixture(t, func(d *settings.Deps) { d.Registry = hidden })
	ctx := t.Context()
	reader := principal(fix.org, model.ScopeSettingsRead)

	page, err := fix.svc.List(ctx, reader, settings.ListQuery{})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	assert.Equal(t, "mail.tone", page.Items[0].Setting.Key)
	assert.Equal(t, "sending.visible_one", page.Items[1].Setting.Key)
	assert.False(t, page.Items[0].Editable, "a read-only key is not editable")
	assert.Empty(t, page.NextAfter)

	first, err := fix.svc.List(ctx, reader, settings.ListQuery{Limit: 1})
	require.NoError(t, err)
	require.Len(t, first.Items, 1)
	assert.Equal(t, "mail.tone", first.NextAfter)
	second, err := fix.svc.List(ctx, reader, settings.ListQuery{Limit: 1, After: first.NextAfter})
	require.NoError(t, err)
	require.Len(t, second.Items, 1)
	assert.Equal(t, "sending.visible_one", second.Items[0].Setting.Key)
	assert.Empty(t, second.NextAfter)

	inCategory, err := fix.svc.List(ctx, reader, settings.ListQuery{Category: "sending"})
	require.NoError(t, err)
	require.Len(t, inCategory.Items, 1, "the hidden setting stays hidden")
	assert.Equal(t, []string{"mail", "sending"}, fix.svc.Categories())

	_, err = fix.svc.List(ctx, reader, settings.ListQuery{Category: "nope"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fix.svc.List(ctx, reader, settings.ListQuery{Limit: 500})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fix.svc.List(ctx, principal(fix.org), settings.ListQuery{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)

	_, err = fix.svc.Get(ctx, reader, "sending.secret_one")
	require.ErrorIs(t, err, model.ErrNotFound, "a setting the organization may not see is not found")
	_, err = fix.svc.Get(ctx, reader, "nothing.here")
	require.ErrorIs(t, err, model.ErrNotFound)
	got, err := fix.svc.Get(ctx, reader, "mail.tone")
	require.NoError(t, err)
	assert.Equal(t, "plain", got.Value)
	_, err = fix.svc.Get(ctx, model.Principal{Scopes: []model.Scope{model.ScopeSettingsRead}}, "mail.tone")
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	writer := fix.owner(fix.org)
	updated, err := fix.svc.Update(ctx, writer, settings.UpdateInput{Key: "mail.tone", Value: "rich"})
	require.NoError(t, err)
	assert.Equal(t, "rich", updated.Value)
	_, err = fix.svc.Update(ctx, writer, settings.UpdateInput{Key: "mail.tone", Value: "fancy"})
	require.ErrorIs(t, err, model.ErrInvalid, "an enum value outside the allowed set is the wrong value")
}

func TestGetShowsEditableOnlyToACallerWhoCanWrite(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	reader, err := fix.svc.Get(t.Context(), principal(fix.org, model.ScopeSettingsRead), settings.KeyDailyQuota)
	require.NoError(t, err)
	assert.False(t, reader.Editable)
	writer, err := fix.svc.Get(t.Context(), fix.owner(fix.org), settings.KeyDailyQuota)
	require.NoError(t, err)
	assert.True(t, writer.Editable)
	assert.Equal(t, int64(100), writer.OrgRange.Max)
	assert.True(t, writer.Setting.Sensitive)
}

// A cached value is dropped by a change made through the same replica.
func TestCacheIsDroppedByAChangeAndBoundedByItsTTL(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	assert.Equal(t, int64(100), effective(t, fix, fix.org, settings.KeyDailyQuota).Value)

	// A write behind the service's back (another replica) is seen after the TTL only.
	require.NoError(t, fix.store.PutOrganizationSetting(ctx, fix.org.ID, model.OrgSetting{
		Key: settings.KeyDailyQuota, Value: "30", UpdatedBy: "other_replica", UpdatedAt: epoch,
	}))
	assert.Equal(t, int64(100), effective(t, fix, fix.org, settings.KeyDailyQuota).Value, "served from the cache")
	fix.clock.Advance(settings.DefaultCacheTTL + time.Second)
	assert.Equal(t, int64(30), effective(t, fix, fix.org, settings.KeyDailyQuota).Value, "reloaded after the TTL")

	// A change through the service is visible at once.
	_, err := fix.svc.Update(ctx, fix.owner(fix.org), settings.UpdateInput{Key: settings.KeyDailyQuota, Value: int64(20)})
	require.NoError(t, err)
	assert.Equal(t, int64(20), effective(t, fix, fix.org, settings.KeyDailyQuota).Value)
	_, err = fix.svc.SetPlatform(ctx, fix.admin, settings.KeyMailboxCount, int64(9))
	require.NoError(t, err)
	unplanned := fix.newOrg(t, "unplanned", "")
	assert.Equal(t, int64(9), effective(t, fix, unplanned, settings.KeyMailboxCount).Value)
}

// A reader that started loading before a write must not put the stale
// snapshot back after the write dropped the cache.
func TestSnapshotLoadedBeforeAWriteIsNotKept(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	store := &slowSettings{SettingsStore: fix.store, release: make(chan struct{}), reached: make(chan struct{})}
	racing := newFixture(t, func(d *settings.Deps) { d.Settings = store })
	done := make(chan settings.Effective, 1)
	go func() {
		got, err := racing.svc.Effective(ctx, racing.org, settings.KeyMailboxCount)
		assert.NoError(t, err)
		done <- got
	}()
	<-store.reached
	_, err := racing.svc.SetPlatform(ctx, racing.admin, settings.KeyMailboxCount, int64(8))
	require.NoError(t, err)
	close(store.release)
	<-done
	unplanned := racing.newOrg(t, "unplanned", "")
	assert.Equal(t, int64(8), effective(t, racing, unplanned, settings.KeyMailboxCount).Value,
		"the platform snapshot read before the write was not cached over it")
}

// slowSettings pauses the first ListPlatformSettings call until released.
type slowSettings struct {
	ports.SettingsStore
	release chan struct{}
	reached chan struct{}
	once    bool
}

func (s *slowSettings) ListPlatformSettings(ctx context.Context) ([]model.PlatformSetting, error) {
	values, err := s.SettingsStore.ListPlatformSettings(ctx)
	if !s.once {
		s.once = true
		close(s.reached)
		<-s.release
	}
	return values, err
}

type failingSettings struct{ ports.SettingsStore }

var errStore = errors.New("store down")

func (failingSettings) ListPlatformSettings(context.Context) ([]model.PlatformSetting, error) {
	return nil, errStore
}

func TestStoreFailureIsReturnedNotGuessed(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	broken := newFixture(t, func(d *settings.Deps) { d.Settings = failingSettings{fix.store} })
	_, err := broken.svc.Effective(t.Context(), broken.org, settings.KeyDailyQuota)
	require.ErrorIs(t, err, errStore, "the gate must not fall back to a guess")
	_, err = broken.svc.Get(t.Context(), broken.owner(broken.org), settings.KeyDailyQuota)
	require.ErrorIs(t, err, errStore)
	_, err = broken.svc.StaffSettings(t.Context(), broken.admin, broken.org.ID, "")
	require.ErrorIs(t, err, errStore)
}

func TestEffectiveOfAnUnregisteredKeyIsNotFound(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.svc.Effective(t.Context(), fix.org, "no.such_key")
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestNewRequiresEveryDependency(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	good := settings.Deps{Settings: fix.store, Orgs: fix.store, Tx: fix.store, Audit: fix.svcAudit(), Clock: fix.clock}
	_, err := settings.New(good)
	require.NoError(t, err)
	for name, mutate := range map[string]func(*settings.Deps){
		"Settings": func(d *settings.Deps) { d.Settings = nil },
		"Orgs":     func(d *settings.Deps) { d.Orgs = nil },
		"Tx":       func(d *settings.Deps) { d.Tx = nil },
		"Audit":    func(d *settings.Deps) { d.Audit = nil },
		"Clock":    func(d *settings.Deps) { d.Clock = nil },
	} {
		deps := good
		mutate(&deps)
		_, err := settings.New(deps)
		require.ErrorContains(t, err, name)
	}
}

func TestStaffValidation(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.svc.StaffSettings(t.Context(), settings.Staff{ID: "staff_ada", Role: "root"}, fix.org.ID, "")
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = fix.svc.StaffSettings(t.Context(), settings.Staff{ID: "a b", Role: settings.StaffAdmin}, fix.org.ID, "")
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestBoolResolvesTheOrganizationsBoolSetting(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()

	got, err := fix.svc.Bool(ctx, fix.org.ID, settings.KeyInheritParentOwnership)
	require.NoError(t, err)
	assert.True(t, got, "inheritance is on by default")

	_, err = fix.svc.Update(ctx, fix.ownerWithSettings(), settings.UpdateInput{Key: settings.KeyInheritParentOwnership, Value: false})
	require.NoError(t, err)
	got, err = fix.svc.Bool(ctx, fix.org.ID, settings.KeyInheritParentOwnership)
	require.NoError(t, err)
	assert.False(t, got)
	other, err := fix.svc.Bool(ctx, fix.other.ID, settings.KeyInheritParentOwnership)
	require.NoError(t, err)
	assert.True(t, other, "another organization keeps the default")

	_, err = fix.svc.Bool(ctx, fix.org.ID, settings.KeyDailyQuota)
	require.ErrorIs(t, err, model.ErrInvalid, "an int setting is not a bool")
	_, err = fix.svc.Bool(ctx, fix.org.ID, "no.such_key")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = fix.svc.Bool(ctx, model.NewOrgID(uuid7(t)), settings.KeyInheritParentOwnership)
	require.ErrorIs(t, err, model.ErrNotFound, "an unknown organization")
}

// ownerWithSettings is the principal of fix.org with the settings scopes.
func (fix *fixture) ownerWithSettings() model.Principal { return fix.owner(fix.org) }
