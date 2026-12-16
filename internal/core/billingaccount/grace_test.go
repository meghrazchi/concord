package billingaccount_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/core/billingaccount"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/settings"
)

func failPayment(t *testing.T, fix *fixture, org model.Organization) {
	t.Helper()
	_, err := fix.send(t, event("evt_fail_"+org.Slug, billing.EventPaymentFailed, org))
	require.NoError(t, err)
}

func TestCheckGrace_restrictsOnlyWhenTheGracePeriodHasEnded(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	failPayment(t, fix, fix.orgA)

	tests := []struct {
		name           string
		advance        time.Duration
		wantPlan       string
		wantRestricted int
	}{
		{"right after the failure", 0, "starter", 0},
		{"six days in", 6 * day, "starter", 0},
		{"a second before the end", day - time.Second, "starter", 0},
		{"at the end of seven days", time.Second, "restricted", 1},
		{"after it, nothing repeats", day, "restricted", 0},
	}
	for _, tc := range tests {
		name := tc.name
		fix.clock.Advance(tc.advance)

		result, err := fix.svc.CheckGrace(t.Context())

		require.NoError(t, err, name)
		assert.Equal(t, tc.wantRestricted, result.Restricted, name)
		assert.Equal(t, tc.wantPlan, fix.planOf(t, fix.orgA), name)
	}
	state, _ := fix.stateOf(t, fix.orgA)
	assert.Equal(t, model.PaymentStateRestricted, state.Status)
	assert.Equal(t, "starter", state.PreviousPlan)
	assert.Equal(t, epoch.Add(7*day), state.RestrictedAt.UTC())
	assert.Contains(t, fix.actions(t, fix.orgA), billingaccount.ActionRestricted)
	assert.Equal(t, "starter", fix.planOf(t, fix.orgB), "an organization that never failed is untouched")
}

func TestCheckGrace_followsTheGraceDaysSetting(t *testing.T) {
	t.Parallel()
	setGraceDays := func(t *testing.T, fix *fixture, days int64) {
		t.Helper()
		_, err := fix.settings.SetPlatform(t.Context(), settings.Staff{ID: "staff_ada", Role: settings.StaffAdmin}, settings.KeyPaymentGraceDays, days)
		require.NoError(t, err)
	}
	t.Run("zero days restricts at once", func(t *testing.T) {
		t.Parallel()
		fix := newFixture(t)
		setGraceDays(t, fix, 0)
		failPayment(t, fix, fix.orgA)

		_, err := fix.svc.CheckGrace(t.Context())

		require.NoError(t, err)
		assert.Equal(t, "restricted", fix.planOf(t, fix.orgA))
	})
	t.Run("a longer period applies to a failure already running", func(t *testing.T) {
		t.Parallel()
		fix := newFixture(t)
		failPayment(t, fix, fix.orgA)
		fix.clock.Advance(8 * day)
		setGraceDays(t, fix, 30)

		_, err := fix.svc.CheckGrace(t.Context())

		require.NoError(t, err)
		assert.Equal(t, "starter", fix.planOf(t, fix.orgA))
	})
}

func TestCheckGrace_aNetTermsInvoiceIsNotRestrictedBeforeItsDueDatePlusGrace(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	failed := event("evt_1", billing.EventPaymentFailed, fix.orgA)
	failed.DueAt = epoch.Add(30 * day)
	_, err := fix.send(t, failed)
	require.NoError(t, err)

	fix.clock.Advance(36 * day)
	_, err = fix.svc.CheckGrace(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "starter", fix.planOf(t, fix.orgA), "30 days of terms and 6 of the 7 grace days")

	fix.clock.Advance(day)
	_, err = fix.svc.CheckGrace(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "restricted", fix.planOf(t, fix.orgA))
}

func TestCheckGrace_recoveryGivesThePreviousPlanBack(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	failPayment(t, fix, fix.orgA)
	fix.clock.Advance(8 * day)
	_, err := fix.svc.CheckGrace(t.Context())
	require.NoError(t, err)
	require.Equal(t, "restricted", fix.planOf(t, fix.orgA))

	_, err = fix.send(t, event("evt_paid", billing.EventPaymentRecovered, fix.orgA))

	require.NoError(t, err)
	assert.Equal(t, "starter", fix.planOf(t, fix.orgA))
	_, found := fix.stateOf(t, fix.orgA)
	assert.False(t, found)

	t.Run("a plan staff set meanwhile stays", func(t *testing.T) {
		t.Parallel()
		other := newFixture(t)
		failPayment(t, other, other.orgA)
		other.clock.Advance(8 * day)
		_, err := other.svc.CheckGrace(t.Context())
		require.NoError(t, err)
		_, err = other.orgsvc.SetPlan(t.Context(), other.orgA.ID, "admin", "scale", "req")
		require.NoError(t, err)

		_, err = other.send(t, event("evt_paid", billing.EventPaymentRecovered, other.orgA))

		require.NoError(t, err)
		assert.Equal(t, "scale", other.planOf(t, other.orgA))
		_, found := other.stateOf(t, other.orgA)
		assert.False(t, found)
	})
}

func TestCheckGrace_recoveryDuringGraceChangesNoPlan(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	failPayment(t, fix, fix.orgA)
	fix.clock.Advance(3 * day)

	_, err := fix.send(t, event("evt_paid", billing.EventPaymentRecovered, fix.orgA))
	require.NoError(t, err)
	fix.clock.Advance(10 * day)
	result, err := fix.svc.CheckGrace(t.Context())

	require.NoError(t, err)
	assert.Zero(t, result.Restricted, "a customer who paid is never restricted afterwards")
	assert.Equal(t, "starter", fix.planOf(t, fix.orgA))
}

func TestCheckGrace_dependencyFailuresRestrictNobody(t *testing.T) {
	t.Parallel()
	t.Run("the plan cannot be changed", func(t *testing.T) {
		t.Parallel()
		broken := errors.New("plans unavailable")
		fix := newFixture(t, func(opts *options) { opts.planSetter = failingPlanSetter{err: broken} })
		failPayment(t, fix, fix.orgA)
		fix.clock.Advance(8 * day)

		result, err := fix.svc.CheckGrace(t.Context())

		require.Error(t, err)
		assert.Equal(t, 1, result.Failed)
		assert.Equal(t, "starter", fix.planOf(t, fix.orgA))
		state, _ := fix.stateOf(t, fix.orgA)
		assert.Equal(t, model.PaymentStateGrace, state.Status, "the next pass tries again")
	})
	t.Run("the settings cannot be read", func(t *testing.T) {
		t.Parallel()
		fix := newFixture(t, func(opts *options) { opts.settings = brokenSettings{} })
		failPayment(t, fix, fix.orgA)
		fix.clock.Advance(8 * day)

		result, err := fix.svc.CheckGrace(t.Context())

		require.Error(t, err)
		assert.Equal(t, 1, result.Failed)
		assert.Equal(t, "starter", fix.planOf(t, fix.orgA), "an organization whose grace days are unknown keeps sending")
	})
	t.Run("a pass that finishes the job after a crash between the two writes", func(t *testing.T) {
		t.Parallel()
		fix := newFixture(t)
		failPayment(t, fix, fix.orgA)
		fix.clock.Advance(8 * day)
		_, err := fix.orgsvc.SetPlan(t.Context(), fix.orgA.ID, billingaccount.ServiceName, "restricted", "crash")
		require.NoError(t, err)

		_, err = fix.svc.CheckGrace(t.Context())

		require.NoError(t, err)
		state, _ := fix.stateOf(t, fix.orgA)
		assert.Equal(t, model.PaymentStateRestricted, state.Status)
		assert.Equal(t, "starter", state.PreviousPlan, "the plan to restore was kept in the state, not read from the restricted organization")
	})
}

// brokenSettings fails every read.
type brokenSettings struct{}

func (brokenSettings) Effective(context.Context, model.Organization, string) (settings.Effective, error) {
	return settings.Effective{}, model.ErrUnavailable
}

func (brokenSettings) ForPlan(context.Context, string, plan.Plan) (settings.Effective, error) {
	return settings.Effective{}, model.ErrUnavailable
}

func TestRun_checksGraceAndForgetsOldEvents(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fix := newFixture(t)
		failPayment(t, fix, fix.orgA)
		fix.clock.Advance(8 * day)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- fix.svc.Run(ctx) }()

		synctest.Wait()

		assert.Equal(t, "restricted", fix.planOf(t, fix.orgA), "the first pass runs at once")
		cancel()
		require.NoError(t, <-done)
	})
}

func TestPruning_forgetsEventIDsAfterTheRetention(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fix := newFixture(t)
		_, err := fix.send(t, event("evt_old", billing.EventPaymentPending, fix.orgA))
		require.NoError(t, err)
		fix.clock.Advance(billingaccount.DefaultEventRetained + time.Hour)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- fix.svc.Run(ctx) }()

		synctest.Wait()

		seen, err := fix.store.Stores().Billing.HasBillingEvent(t.Context(), "memory", "evt_old")
		require.NoError(t, err)
		assert.False(t, seen)
		cancel()
		require.NoError(t, <-done)
	})
}

func TestNew_refusesBadConfiguration(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	deps := billingaccount.Deps{
		Provider: fix.provider, Store: fix.store.Stores().Billing, Orgs: fix.store.Stores().Organizations, Tx: fix.store, Audit: fix.audit,
		Plans: fix.plans, PlanSetter: fix.orgsvc, Settings: fix.settings, Clock: fix.clock,
	}
	for name, cfg := range map[string]billingaccount.Config{
		"an interval under a minute":                    {Interval: time.Second},
		"a retention shorter than the provider retries": {EventRetention: day},
		"a drift interval under an hour":                {DriftInterval: time.Minute},
	} {
		_, err := billingaccount.New(deps, cfg)
		require.Error(t, err, name)
	}
	_, err := billingaccount.New(billingaccount.Deps{}, billingaccount.Config{})
	require.Error(t, err)
	svc, err := billingaccount.New(deps, billingaccount.Config{})
	require.NoError(t, err)
	assert.Equal(t, billingaccount.DefaultInterval, svc.Config().Interval)
}
