package organization_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/organization"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/settings"
)

// A plan change (ADR-032 point 4) recomputes the limits from the new plan,
// keeps the organization's overrides and values, and drops the organization's
// cached settings at once. It is applied twice to prove it is idempotent.
func TestSetPlanRecomputesLimitsKeepsOverridesAndDropsTheSettingsCache(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	plans, err := plan.Default()
	require.NoError(t, err)
	catalog, err := settings.New(settings.Deps{
		Settings: fix.store, Orgs: fix.store, Tx: fix.store, Audit: fix.audit, Clock: fix.clock, Plans: plans,
	})
	require.NoError(t, err)
	svc, err := organization.New(organization.Deps{
		Tx: fix.store, Audit: fix.audit, Clock: fix.clock, Plans: plans, Invalidator: organization.Invalidators{fix.inval, catalog},
	})
	require.NoError(t, err)

	org, err := fix.store.SetOrganizationPlan(ctx, fix.org, "free")
	require.NoError(t, err)
	_, err = catalog.SetOverride(ctx, settings.Staff{ID: "staff_ada", Role: settings.StaffAdmin}, settings.OverrideInput{
		OrgID: org.ID, Key: settings.KeyMailboxCount, Value: int64(7), Reason: "pilot", Ticket: "SUP-7",
	})
	require.NoError(t, err)

	effective := func(key string) settings.Effective {
		t.Helper()
		current, err := fix.store.Stores().Organizations.GetOrganization(ctx, org.ID)
		require.NoError(t, err)
		got, err := catalog.Effective(ctx, current, key)
		require.NoError(t, err)
		return got
	}
	before := effective(settings.KeyDailyQuota)
	assert.Equal(t, int64(1000), before.Value)
	assert.Equal(t, settings.SourcePlan, before.Source)

	// Another replica stores the organization's own choice; this replica
	// still holds the cached layers.
	require.NoError(t, fix.store.PutOrganizationSetting(ctx, org.ID, model.OrgSetting{
		Key: settings.KeyDailyQuota, Value: "500", UpdatedBy: "usr_other_replica", UpdatedAt: epoch,
	}))
	assert.Equal(t, int64(1000), effective(settings.KeyDailyQuota).Value, "the cache holds until the plan changes")

	for range 2 {
		changed, err := svc.SetPlan(ctx, org.ID, "billing", "starter", "req-1")
		require.NoError(t, err)
		assert.Equal(t, "starter", changed.Plan)

		quota := effective(settings.KeyDailyQuota)
		assert.Equal(t, int64(500), quota.Value, "the cache was dropped at once, not after its TTL")
		assert.Equal(t, settings.SourceOrganization, quota.Source)
		assert.Equal(t, "starter", quota.PlanName)
		assert.Equal(t, int64(10_000), quota.OrgRange.Max, "the range is recomputed from the new plan")

		mcp := effective(settings.KeyMCPHourlyBudget)
		assert.Equal(t, int64(200), mcp.Value, "a plan value follows the new plan")
		assert.Equal(t, settings.SourcePlan, mcp.Source)

		mailboxes := effective(settings.KeyMailboxCount)
		assert.Equal(t, int64(7), mailboxes.Value, "the staff override is kept")
		assert.Equal(t, settings.SourceOverride, mailboxes.Source)
	}
}
