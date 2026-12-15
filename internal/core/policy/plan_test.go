package policy_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const testPlans = `
version: 1
default_plan: tiny
restricted_plan: tiny
plans:
  tiny: {daily_sends: 2, mailboxes: 1, storage_bytes: 1, mcp_hourly_budget: 2, max_body_retention_days: 30}
  roomy: {daily_sends: 50, mailboxes: 1, storage_bytes: 1, mcp_hourly_budget: 40, max_body_retention_days: 30}
`

func planEngine(t *testing.T, fixture *env) *policy.Engine {
	t.Helper()
	catalog, err := plan.Parse([]byte(testPlans))
	require.NoError(t, err)
	deps := fixture.deps()
	deps.Plans = catalog
	engine, err := policy.New(deps, fixture.cfg, fixture.clock)
	require.NoError(t, err)
	return engine
}

func TestDailyQuotaFollowsThePlan(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.orgs.org.DailySendQuota = 1000 // the legacy column is ignored once a plan is set
	fixture.orgs.org.Plan = "tiny"
	engine := planEngine(t, fixture)

	_, err := engine.Evaluate(t.Context(), input())
	require.NoError(t, err)
	_, err = engine.Evaluate(t.Context(), input())
	rej := requireReason(t, err, reason.QuotaExceeded)
	assert.Equal(t, "tiny", rej.Metadata["plan"])
	assert.Equal(t, "2", rej.Metadata["limit"])
	assert.NotEmpty(t, rej.Metadata["retry_after"])
}

func TestChangingThePlanChangesTheLimitAtOnce(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.orgs.org.Plan = "tiny"
	engine := planEngine(t, fixture)
	_, err := engine.Evaluate(t.Context(), input())
	require.NoError(t, err)

	fixture.orgs.org.Plan = "roomy"
	_, err = engine.Evaluate(t.Context(), input())
	require.NoError(t, err, "the new plan's limit applies to the next send")
}

func TestOrganizationWithoutAPlanKeepsItsOwnQuota(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.orgs.org.DailySendQuota = 2
	engine := planEngine(t, fixture)
	_, err := engine.Evaluate(t.Context(), input())
	require.NoError(t, err)
	_, err = engine.Evaluate(t.Context(), input())
	rej := requireReason(t, err, reason.QuotaExceeded)
	assert.NotContains(t, rej.Metadata, "plan")
}

func TestUnknownPlanFallsBackToTheOwnQuota(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.orgs.org.Plan = "retired"
	fixture.orgs.org.DailySendQuota = 1000
	engine := planEngine(t, fixture)
	_, err := engine.Evaluate(t.Context(), input())
	require.NoError(t, err)
}

func TestMCPBudgetFollowsThePlan(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.cfg.MCPHourlyBudget = 1000
	fixture.orgs.org.Plan = "tiny"
	engine := planEngine(t, fixture)
	in := input()
	in.Principal.Kind = model.CredentialMCP
	_, err := engine.Evaluate(t.Context(), in)
	require.NoError(t, err)
	_, err = engine.Evaluate(t.Context(), in)
	requireReason(t, err, reason.QuotaExceeded)
}
