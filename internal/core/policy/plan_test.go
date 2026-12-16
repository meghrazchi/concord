package policy_test

import (
	"context"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const testPlans = `
version: 1
default_plan: tiny
restricted_plan: tiny
plans:
  tiny: {daily_sends: 2, mailboxes: 1, storage_bytes: 1048576, mcp_hourly_budget: 2, max_body_retention_days: 30}
  roomy: {daily_sends: 50, mailboxes: 1, storage_bytes: 1048576, mcp_hourly_budget: 40, max_body_retention_days: 30}
`

// catalog is the settings catalog the gates read, over an in-memory store.
type catalog struct {
	*settings.Service
	store *memory.Store
}

// newCatalog builds the catalog with the test plans; mcpEnvBudget is the
// budget of an organization without a plan.
func newCatalog(t *testing.T, fixture *env, mcpEnvBudget int64) *catalog {
	t.Helper()
	plans, err := plan.Parse([]byte(testPlans))
	require.NoError(t, err)
	store := memory.New()
	require.NoError(t, store.CreateOrganization(t.Context(), model.Organization{
		ID: orgID, Slug: "acme", Name: "Acme", TrustTier: model.TrustVerified, CreatedAt: fixedNow,
	}))
	svc, err := settings.New(settings.Deps{
		Settings: store, Orgs: store, Tx: store, Audit: audit.NewRecorder(idgen.New(fixture.clock), fixture.clock), Clock: fixture.clock,
		Plans: plans, UnplannedDefaults: map[string]int64{settings.KeyMCPHourlyBudget: mcpEnvBudget},
	})
	require.NoError(t, err)
	return &catalog{Service: svc, store: store}
}

func (c *catalog) override(t *testing.T, key string, value int64) {
	t.Helper()
	_, err := c.SetOverride(t.Context(), settings.Staff{ID: "staff_ada", Role: settings.StaffAdmin}, settings.OverrideInput{
		OrgID: orgID, Key: key, Value: value, Reason: "test", Ticket: "SUP-1",
	})
	require.NoError(t, err)
}

func planEngine(t *testing.T, fixture *env) (*policy.Engine, *catalog) {
	t.Helper()
	cat := newCatalog(t, fixture, int64(fixture.cfg.MCPHourlyBudget))
	deps := fixture.deps()
	deps.Settings = cat.Service
	engine, err := policy.New(deps, fixture.cfg, fixture.clock)
	require.NoError(t, err)
	return engine, cat
}

func TestDailyQuotaFollowsThePlan(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.orgs.org.DailySendQuota = 1000 // the legacy column is ignored once a plan is set
	fixture.orgs.org.Plan = "tiny"
	engine, _ := planEngine(t, fixture)

	_, err := engine.Evaluate(t.Context(), input())
	require.NoError(t, err)
	_, err = engine.Evaluate(t.Context(), input())
	rej := requireReason(t, err, reason.QuotaExceeded)
	assert.Equal(t, "tiny", rej.Metadata["plan"])
	assert.Equal(t, "2", rej.Metadata["limit"])
	assert.Equal(t, "plan", rej.Metadata["source"])
	assert.NotEmpty(t, rej.Metadata["retry_after"])
}

func TestChangingThePlanChangesTheLimitAtOnce(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.orgs.org.Plan = "tiny"
	engine, _ := planEngine(t, fixture)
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
	engine, _ := planEngine(t, fixture)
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
	engine, _ := planEngine(t, fixture)
	_, err := engine.Evaluate(t.Context(), input())
	require.NoError(t, err)
}

func TestMCPBudgetFollowsThePlan(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.cfg.MCPHourlyBudget = 1000
	fixture.orgs.org.Plan = "tiny"
	engine, _ := planEngine(t, fixture)
	in := input()
	in.Principal.Kind = model.CredentialMCP
	_, err := engine.Evaluate(t.Context(), in)
	require.NoError(t, err)
	_, err = engine.Evaluate(t.Context(), in)
	requireReason(t, err, reason.QuotaExceeded)
}

// Without a plan the MCP budget is the environment's, as before the catalog.
func TestMCPBudgetWithoutAPlanIsTheEnvironmentBudget(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.cfg.MCPHourlyBudget = 2
	engine, _ := planEngine(t, fixture)
	in := input()
	in.Principal.Kind = model.CredentialMCP
	_, err := engine.Evaluate(t.Context(), in)
	require.NoError(t, err)
	_, err = engine.Evaluate(t.Context(), in)
	requireReason(t, err, reason.QuotaExceeded)
}

// The point of the catalog: a staff override changes what the gates enforce.
func TestStaffOverrideChangesTheDailyQuotaGate(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.orgs.org.Plan = "tiny"
	engine, cat := planEngine(t, fixture)
	// Each message has two recipients: the plan's 2 allow one message.
	_, err := engine.Evaluate(t.Context(), input())
	require.NoError(t, err)
	_, err = engine.Evaluate(t.Context(), input())
	requireReason(t, err, reason.QuotaExceeded)

	cat.override(t, settings.KeyDailyQuota, 5)
	_, err = engine.Evaluate(t.Context(), input())
	require.NoError(t, err, "the override raises the limit above the plan, at once")
	_, err = engine.Evaluate(t.Context(), input())
	rej := requireReason(t, err, reason.QuotaExceeded)
	assert.Equal(t, "5", rej.Metadata["limit"])
	assert.Equal(t, "override", rej.Metadata["source"], "the refusal says the limit is an override")
}

func TestOrganizationChoiceLowersTheDailyQuotaGate(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.orgs.org.Plan = "roomy"
	engine, cat := planEngine(t, fixture)
	owner := model.Principal{OrgID: orgID, CredentialID: credID, Scopes: []model.Scope{model.ScopeSettingsWrite}}
	_, err := cat.Update(t.Context(), owner, settings.UpdateInput{Key: settings.KeyDailyQuota, Value: int64(2)})
	require.NoError(t, err)
	_, err = engine.Evaluate(t.Context(), input())
	require.NoError(t, err)
	_, err = engine.Evaluate(t.Context(), input())
	rej := requireReason(t, err, reason.QuotaExceeded)
	assert.Equal(t, "organization", rej.Metadata["source"])
}

func TestStaffOverrideChangesTheMCPBudgetGate(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.orgs.org.Plan = "roomy" // 40 recipients an hour for an agent
	engine, cat := planEngine(t, fixture)
	in := input()
	in.Principal.Kind = model.CredentialMCP
	cat.override(t, settings.KeyMCPHourlyBudget, 2)
	_, err := engine.Evaluate(t.Context(), in)
	require.NoError(t, err)
	_, err = engine.Evaluate(t.Context(), in)
	requireReason(t, err, reason.QuotaExceeded)
	cat.override(t, settings.KeyMCPHourlyBudget, 10)
	_, err = engine.Evaluate(t.Context(), in)
	require.NoError(t, err, "a changed override applies to the next send")
}

type brokenResolver struct{}

func (brokenResolver) Effective(context.Context, model.Organization, string) (settings.Effective, error) {
	return settings.Effective{}, errBoom
}

type textResolver struct{}

func (textResolver) Effective(context.Context, model.Organization, string) (settings.Effective, error) {
	return settings.Effective{Value: "ten"}, nil
}

type hugeResolver struct{}

func (hugeResolver) Effective(context.Context, model.Organization, string) (settings.Effective, error) {
	return settings.Effective{Value: int64(math.MaxInt32) + 1}, nil
}

type negativeResolver struct{}

func (negativeResolver) Effective(context.Context, model.Organization, string) (settings.Effective, error) {
	return settings.Effective{Value: int64(-1)}, nil
}

// A catalog that cannot answer, or answers a limit no gate accepts, fails
// the send closed, never open.
func TestGatesFailClosedWhenTheCatalogFails(t *testing.T) {
	t.Parallel()
	for name, resolver := range map[string]policy.LimitResolver{
		"unavailable": brokenResolver{}, "not a number": textResolver{},
		"above the gate range": hugeResolver{}, "negative": negativeResolver{},
	} {
		fixture := newEnv()
		deps := fixture.deps()
		deps.Settings = resolver
		engine, err := policy.New(deps, fixture.cfg, fixture.clock)
		require.NoError(t, err)
		_, err = engine.Evaluate(t.Context(), input())
		requireReason(t, err, reason.Unavailable)

		in := input()
		in.Principal.Kind = model.CredentialMCP
		_, err = engine.Evaluate(t.Context(), in)
		require.Error(t, err, name)
	}
}
