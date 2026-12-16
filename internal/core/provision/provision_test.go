package provision_test

import (
	"context"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/provision"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var epoch = time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

func newUUID(t *testing.T) model.UUID {
	t.Helper()
	u, err := model.NewUUIDv7(epoch, rand.Reader)
	require.NoError(t, err)
	return u
}

func shippedPlans(t *testing.T) *plan.Catalog {
	t.Helper()
	plans, err := plan.Default()
	require.NoError(t, err)
	return plans
}

func TestNewOrganizationAppliesTheSignupDefaults(t *testing.T) {
	t.Parallel()
	plans := shippedPlans(t)
	input := provision.NewOrganizationInput{
		ID: model.NewOrgID(newUUID(t)), Slug: "acme", Name: "Acme", Creator: model.NewUserID(newUUID(t)), Now: epoch,
	}
	tests := map[string]struct {
		plans    *plan.Catalog
		wantPlan string
	}{
		"the default plan of plans.yaml": {plans: plans, wantPlan: plans.DefaultName()},
		"no plan catalog leaves no plan": {plans: nil, wantPlan: ""},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			org, owner := provision.NewOrganization(tt.plans, input)
			assert.Equal(t, tt.wantPlan, org.Plan)
			assert.Equal(t, model.TrustProbation, org.TrustTier)
			assert.Equal(t, input.ID, owner.OrgID)
			assert.Equal(t, input.Creator, owner.UserID)
			assert.Equal(t, model.RoleOwner, owner.Role)
			// Applying the event again yields the same state.
			againOrg, againOwner := provision.NewOrganization(tt.plans, input)
			assert.Equal(t, org, againOrg)
			assert.Equal(t, owner, againOwner)
		})
	}
}

// The default retention is the schema default of the organization row; it must
// fit the ceiling of the plan every new organization gets.
func TestDefaultRetentionFitsTheDefaultPlan(t *testing.T) {
	t.Parallel()
	plans := shippedPlans(t)
	free, err := plans.Lookup(plans.DefaultName())
	require.NoError(t, err)
	assert.LessOrEqual(t, model.DefaultTxBodyPurgeDays, free.MaxBodyRetentionDays)
}

type env struct {
	store *memory.Store
	svc   *settings.Service
}

func newEnv(t *testing.T) *env {
	t.Helper()
	clk := clock.NewManual(epoch)
	store := memory.New()
	svc, err := settings.New(settings.Deps{
		Settings: store, Orgs: store, Tx: store, Audit: audit.NewRecorder(idgen.New(clk), clk), Clock: clk, Plans: shippedPlans(t),
	})
	require.NoError(t, err)
	return &env{store: store, svc: svc}
}

func (e *env) newOrg(t *testing.T, planName string) model.Organization {
	t.Helper()
	org := model.Organization{
		ID: model.NewOrgID(newUUID(t)), Slug: "org-" + planName, Name: "Org", TrustTier: model.TrustVerified, Plan: planName,
		DailySendQuota: 2000, CreatedAt: epoch,
	}
	require.NoError(t, e.store.CreateOrganization(t.Context(), org))
	return org
}

func TestNewOrganizationRequiresMFAByDefault(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	org := e.newOrg(t, "free")
	for range 2 { // applied twice: the same answer
		got, err := e.svc.Effective(t.Context(), org, settings.KeyMFARequired)
		require.NoError(t, err)
		assert.Equal(t, true, got.Value)
		assert.Equal(t, settings.SourceDefault, got.Source)
	}
}

func TestMailboxLimits(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		plan         string
		wantEnforced bool
		wantMax      int
		wantQuota    int64
	}{
		"no plan keeps the platform quota and no limit": {plan: "", wantEnforced: false, wantMax: 1, wantQuota: model.DefaultMailboxQuota},
		"free":    {plan: "free", wantEnforced: true, wantMax: 1, wantQuota: 1 << 30},
		"starter": {plan: "starter", wantEnforced: true, wantMax: 10, wantQuota: 10 << 30},
		"scale":   {plan: "scale", wantEnforced: true, wantMax: 1000, wantQuota: model.MaxMailboxQuota},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			org := e.newOrg(t, tt.plan)
			for range 2 { // applied twice: the same limits
				limits, err := provision.ResolveMailboxLimits(t.Context(), e.svc, org)
				require.NoError(t, err)
				assert.Equal(t, tt.wantEnforced, limits.Enforced)
				assert.Equal(t, tt.wantMax, limits.MaxCount)
				assert.Equal(t, tt.wantQuota, limits.DefaultQuota())
			}
		})
	}
}

func TestCheckMailboxCount(t *testing.T) {
	t.Parallel()
	free := provision.MailboxLimits{Enforced: true, MaxCount: 1}
	tests := map[string]struct {
		limits   provision.MailboxLimits
		existing int
		refused  bool
	}{
		"below the limit":             {free, 0, false},
		"at the limit":                {free, 1, true},
		"above the limit":             {free, 5, true},
		"not enforced without a plan": {provision.MailboxLimits{}, 100, false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := tt.limits.CheckMailboxCount(tt.existing)
			if !tt.refused {
				require.NoError(t, err)
				return
			}
			var rejection *model.RejectionError
			require.ErrorAs(t, err, &rejection)
			assert.Equal(t, reason.QuotaExceeded, rejection.Reason)
			assert.Equal(t, settings.KeyMailboxCount, rejection.Metadata["key"])
		})
	}
}

func TestResolveMailboxLimitsFollowsAStaffOverride(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	org := e.newOrg(t, "free")
	_, err := e.svc.SetOverride(t.Context(), settings.Staff{ID: "staff_ada", Role: settings.StaffAdmin}, settings.OverrideInput{
		OrgID: org.ID, Key: settings.KeyMailboxCount, Value: int64(3), Reason: "pilot", Ticket: "SUP-1",
	})
	require.NoError(t, err)
	limits, err := provision.ResolveMailboxLimits(t.Context(), e.svc, org)
	require.NoError(t, err)
	assert.Equal(t, 3, limits.MaxCount, "an override may exceed the plan")
}

type failingLimits struct{ err error }

func (f failingLimits) Effective(_ context.Context, _ model.Organization, _ string) (settings.Effective, error) {
	return settings.Effective{}, f.err
}

type wrongTypeLimits struct{}

func (wrongTypeLimits) Effective(_ context.Context, _ model.Organization, _ string) (settings.Effective, error) {
	return settings.Effective{Value: "text"}, nil
}

func TestResolveMailboxLimitsErrors(t *testing.T) {
	t.Parallel()
	boom := errors.New("store down")
	_, err := provision.ResolveMailboxLimits(t.Context(), failingLimits{err: boom}, model.Organization{})
	require.ErrorIs(t, err, boom)
	_, err = provision.ResolveMailboxLimits(t.Context(), wrongTypeLimits{}, model.Organization{})
	require.Error(t, err)
}
