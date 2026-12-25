package settings_test

import (
	"crypto/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var epoch = time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

// testPlans are two plans with round limits; "roomy" is larger than "tiny".
const testPlans = `
version: 1
default_plan: tiny
restricted_plan: tiny
plans:
  tiny: {daily_sends: 100, mailboxes: 1, storage_bytes: 1048576, mcp_hourly_budget: 10, max_body_retention_days: 30}
  roomy: {daily_sends: 5000, mailboxes: 5, storage_bytes: 2097152, mcp_hourly_budget: 400, max_body_retention_days: 60}
`

type fixture struct {
	store *memory.Store
	clock *clock.Manual
	svc   *settings.Service
	org   model.Organization
	other model.Organization
	admin settings.Staff
}

func uuid7(t *testing.T) model.UUID {
	t.Helper()
	u, err := model.NewUUIDv7(epoch, rand.Reader)
	require.NoError(t, err)
	return u
}

func newFixture(t *testing.T, mutate ...func(*settings.Deps)) *fixture {
	t.Helper()
	clk := clock.NewManual(epoch)
	store := memory.New()
	plans, err := plan.Parse([]byte(testPlans))
	require.NoError(t, err)
	deps := settings.Deps{
		Settings: store, Orgs: store, Tx: store, Audit: audit.NewRecorder(idgen.New(clk), clk), Clock: clk, Plans: plans,
		UnplannedDefaults: map[string]int64{settings.KeyMCPHourlyBudget: 77},
	}
	for _, apply := range mutate {
		apply(&deps)
	}
	svc, err := settings.New(deps)
	require.NoError(t, err)
	fix := &fixture{store: store, clock: clk, svc: svc, admin: settings.Staff{ID: "staff_ada", Role: settings.StaffAdmin}}
	fix.org = fix.newOrg(t, "acme", "tiny")
	fix.other = fix.newOrg(t, "other", "tiny")
	return fix
}

func (fix *fixture) newOrg(t *testing.T, slug, planName string) model.Organization {
	t.Helper()
	org := model.Organization{
		ID: model.NewOrgID(uuid7(t)), Slug: slug, Name: slug, TrustTier: model.TrustVerified, Plan: planName,
		DailySendQuota: 2000, CreatedAt: epoch.Add(-24 * time.Hour),
	}
	require.NoError(t, fix.store.CreateOrganization(t.Context(), org))
	return org
}

// principal is an API key of org with scopes.
func principal(org model.Organization, scopes ...model.Scope) model.Principal {
	return model.Principal{
		OrgID: org.ID, CredentialID: model.NewCredentialID(model.UUID{1}), Kind: model.CredentialLive, Scopes: scopes,
	}
}

func (fix *fixture) owner(org model.Organization) model.Principal {
	return principal(org, model.ScopeSettingsRead, model.ScopeSettingsWrite)
}

// setPlan changes the organization's plan like AdminService.SetOrganizationPlan.
func (fix *fixture) setPlan(t *testing.T, org *model.Organization, name string) {
	t.Helper()
	updated, err := fix.store.SetOrganizationPlan(t.Context(), org.ID, name)
	require.NoError(t, err)
	*org = updated
}

// actors returns the audit actor types and actions of org, newest first.
func (fix *fixture) audit(t *testing.T, org model.Organization) []model.AuditEvent {
	t.Helper()
	page, err := fix.store.Stores().Audit.ListAudit(t.Context(), org.ID, model.AuditFilter{}, model.PageRequest{Size: 100})
	require.NoError(t, err)
	return page.Items
}

// svcAudit returns an audit recorder over the fixture's clock.
func (fix *fixture) svcAudit() *audit.Recorder {
	return audit.NewRecorder(idgen.New(fix.clock), fix.clock)
}
