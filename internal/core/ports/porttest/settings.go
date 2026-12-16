package porttest

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func orgSettingOf(key, value string, n int) model.OrgSetting {
	return model.OrgSetting{Key: key, Value: value, UpdatedBy: "key_01JE5Z3W3Q8V7K2N4M6P8R0T2V", UpdatedAt: at(n)}
}

func overrideOf(key, value string, n int) model.SettingOverride {
	return model.SettingOverride{
		Key: key, Value: value, Reason: "launch week", Ticket: "SUP-1042", CreatedBy: "staff_ada", CreatedAt: at(n),
	}
}

// RunSettingsStoreSuite runs the ports.SettingsStore contract.
func RunSettingsStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("OrganizationValues", func(t *testing.T) { t.Parallel(); settingsOrgValues(t, newStores) })
	t.Run("Overrides", func(t *testing.T) { t.Parallel(); settingsOverrides(t, newStores) })
	t.Run("PlatformValues", func(t *testing.T) { t.Parallel(); settingsPlatformValues(t, newStores) })
	t.Run("TenantIsolation", func(t *testing.T) { t.Parallel(); settingsTenantIsolation(t, newStores) })
	t.Run("Validation", func(t *testing.T) { t.Parallel(); settingsValidation(t, newStores) })
	t.Run("ListsAreBounded", func(t *testing.T) { t.Parallel(); settingsListsAreBounded(t, newStores) })
}

func settingsOrgValues(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)

	listed, err := stores.Settings.ListOrganizationSettings(ctx, org.ID)
	require.NoError(t, err)
	assert.Empty(t, listed)

	require.NoError(t, stores.Settings.PutOrganizationSetting(ctx, org.ID, orgSettingOf("sending.mcp_hourly_budget", "20", 1)))
	require.NoError(t, stores.Settings.PutOrganizationSetting(ctx, org.ID, orgSettingOf("sending.daily_quota", "500", 2)))
	require.NoError(t, stores.Settings.PutOrganizationSetting(ctx, org.ID, orgSettingOf("sending.daily_quota", "600", 3)))

	listed, err = stores.Settings.ListOrganizationSettings(ctx, org.ID)
	require.NoError(t, err)
	require.Len(t, listed, 2, "putting a key twice replaces it")
	assert.Equal(t, "sending.daily_quota", listed[0].Key, "ordered by key")
	assert.Equal(t, "600", listed[0].Value)
	sameTime(t, at(3), listed[0].UpdatedAt)
	assert.Equal(t, "sending.mcp_hourly_budget", listed[1].Key)

	removed, err := stores.Settings.DeleteOrganizationSetting(ctx, org.ID, "sending.daily_quota")
	require.NoError(t, err)
	assert.True(t, removed)
	removed, err = stores.Settings.DeleteOrganizationSetting(ctx, org.ID, "sending.daily_quota")
	require.NoError(t, err)
	assert.False(t, removed, "deleting twice is not an error")
	listed, err = stores.Settings.ListOrganizationSettings(ctx, org.ID)
	require.NoError(t, err)
	assert.Len(t, listed, 1)

	unknown := model.NewOrgID(newUUID(t))
	err = stores.Settings.PutOrganizationSetting(ctx, unknown, orgSettingOf("sending.daily_quota", "1", 1))
	require.ErrorIs(t, err, model.ErrNotFound, "no value for an organization that does not exist")
}

func settingsOverrides(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)

	expiring := overrideOf("sending.daily_quota", "50000", 1)
	expiring.ExpiresAt = at(1000)
	require.NoError(t, stores.Settings.PutSettingOverride(ctx, org.ID, expiring))
	require.NoError(t, stores.Settings.PutSettingOverride(ctx, org.ID, overrideOf("sending.mcp_hourly_budget", "900", 2)))

	listed, err := stores.Settings.ListSettingOverrides(ctx, org.ID)
	require.NoError(t, err)
	require.Len(t, listed, 2)
	assert.Equal(t, "sending.daily_quota", listed[0].Key)
	assert.Equal(t, "50000", listed[0].Value)
	assert.Equal(t, "launch week", listed[0].Reason)
	assert.Equal(t, "SUP-1042", listed[0].Ticket)
	assert.Equal(t, "staff_ada", listed[0].CreatedBy)
	sameTime(t, at(1000), listed[0].ExpiresAt)
	assert.True(t, listed[1].ExpiresAt.IsZero(), "no expiry stays no expiry")

	replacement := overrideOf("sending.daily_quota", "70000", 3)
	require.NoError(t, stores.Settings.PutSettingOverride(ctx, org.ID, replacement))
	listed, err = stores.Settings.ListSettingOverrides(ctx, org.ID)
	require.NoError(t, err)
	require.Len(t, listed, 2)
	assert.Equal(t, "70000", listed[0].Value, "a second override of a key replaces the first")
	assert.True(t, listed[0].ExpiresAt.IsZero())

	removed, err := stores.Settings.DeleteSettingOverride(ctx, org.ID, "sending.daily_quota")
	require.NoError(t, err)
	assert.True(t, removed)
	removed, err = stores.Settings.DeleteSettingOverride(ctx, org.ID, "sending.daily_quota")
	require.NoError(t, err)
	assert.False(t, removed)

	err = stores.Settings.PutSettingOverride(ctx, model.NewOrgID(newUUID(t)), overrideOf("sending.daily_quota", "1", 1))
	require.ErrorIs(t, err, model.ErrNotFound)
}

func settingsPlatformValues(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)

	listed, err := stores.Settings.ListPlatformSettings(ctx)
	require.NoError(t, err)
	assert.Empty(t, listed)

	value := model.PlatformSetting{Key: "sending.daily_quota", Value: "2000", UpdatedBy: "staff_ada", UpdatedAt: at(1)}
	require.NoError(t, stores.Settings.PutPlatformSetting(ctx, value))
	value.Value, value.UpdatedAt = "3000", at(2)
	require.NoError(t, stores.Settings.PutPlatformSetting(ctx, value))
	require.NoError(t, stores.Settings.PutPlatformSetting(ctx, model.PlatformSetting{
		Key: "retention.max_body_days", Value: "45", UpdatedBy: "staff_ada", UpdatedAt: at(3),
	}))

	listed, err = stores.Settings.ListPlatformSettings(ctx)
	require.NoError(t, err)
	require.Len(t, listed, 2)
	assert.Equal(t, "retention.max_body_days", listed[0].Key, "ordered by key")
	assert.Equal(t, "3000", listed[1].Value)
	assert.Equal(t, "staff_ada", listed[1].UpdatedBy)
	sameTime(t, at(2), listed[1].UpdatedAt)

	removed, err := stores.Settings.DeletePlatformSetting(ctx, "sending.daily_quota")
	require.NoError(t, err)
	assert.True(t, removed)
	removed, err = stores.Settings.DeletePlatformSetting(ctx, "sending.daily_quota")
	require.NoError(t, err)
	assert.False(t, removed)
}

func settingsTenantIsolation(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	require.NoError(t, stores.Settings.PutOrganizationSetting(ctx, orgA.ID, orgSettingOf("sending.daily_quota", "500", 1)))
	require.NoError(t, stores.Settings.PutSettingOverride(ctx, orgA.ID, overrideOf("sending.daily_quota", "9000", 1)))

	values, err := stores.Settings.ListOrganizationSettings(ctx, orgB.ID)
	require.NoError(t, err)
	assert.Empty(t, values, "orgB sees none of orgA's values")
	overrides, err := stores.Settings.ListSettingOverrides(ctx, orgB.ID)
	require.NoError(t, err)
	assert.Empty(t, overrides, "orgB sees none of orgA's overrides")

	removed, err := stores.Settings.DeleteOrganizationSetting(ctx, orgB.ID, "sending.daily_quota")
	require.NoError(t, err)
	assert.False(t, removed, "orgB cannot delete orgA's value")
	removed, err = stores.Settings.DeleteSettingOverride(ctx, orgB.ID, "sending.daily_quota")
	require.NoError(t, err)
	assert.False(t, removed, "orgB cannot delete orgA's override")

	values, err = stores.Settings.ListOrganizationSettings(ctx, orgA.ID)
	require.NoError(t, err)
	assert.Len(t, values, 1)
	overrides, err = stores.Settings.ListSettingOverrides(ctx, orgA.ID)
	require.NoError(t, err)
	assert.Len(t, overrides, 1)
}

func settingsValidation(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)

	badValue := orgSettingOf("sending.daily_quota", "", 1)
	badKey := orgSettingOf("Sending", "1", 1)
	noTime := orgSettingOf("sending.daily_quota", "1", 1)
	noTime.UpdatedAt = time.Time{}
	for name, value := range map[string]model.OrgSetting{"empty value": badValue, "bad key": badKey, "no time": noTime} {
		require.ErrorIs(t, stores.Settings.PutOrganizationSetting(ctx, org.ID, value), model.ErrInvalid, name)
	}

	noReason := overrideOf("sending.daily_quota", "1", 1)
	noReason.Reason = " "
	noTicket := overrideOf("sending.daily_quota", "1", 1)
	noTicket.Ticket = ""
	longReason := overrideOf("sending.daily_quota", "1", 1)
	longReason.Reason = fmt.Sprintf("%*s", model.MaxSettingReasonLen+1, "x")
	for name, invalid := range map[string]*model.SettingOverride{"no reason": &noReason, "no ticket": &noTicket, "long reason": &longReason} {
		require.ErrorIs(t, stores.Settings.PutSettingOverride(ctx, org.ID, *invalid), model.ErrInvalid, name)
	}
	require.ErrorIs(t, stores.Settings.PutPlatformSetting(ctx, model.PlatformSetting{Key: "x", Value: "1", UpdatedBy: "a", UpdatedAt: at(1)}), model.ErrInvalid)
}

func settingsListsAreBounded(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	for i := range 3 {
		require.NoError(t, stores.Settings.PutOrganizationSetting(ctx, org.ID, orgSettingOf(fmt.Sprintf("test.key_%d", i), "1", i+1)))
	}
	listed, err := stores.Settings.ListOrganizationSettings(ctx, org.ID)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(listed), model.MaxSettingRows)
}
