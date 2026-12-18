package billingaccount_test

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
	billingfile "github.com/meghrazchi/concord/internal/billing/file"
	billingmemory "github.com/meghrazchi/concord/internal/billing/memory"
	"github.com/meghrazchi/concord/internal/core/billingaccount"
	"github.com/meghrazchi/concord/internal/core/model"
)

func TestHandleWebhook_refusesARequestThatDoesNotVerify(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)

	for name, header := range map[string]http.Header{
		"no signature":    {},
		"wrong signature": {billingmemory.SignatureHeader: {billing.SignHMAC([]byte("another secret"), []byte("{}"))}},
	} {
		_, err := fix.svc.HandleWebhook(t.Context(), header, []byte("{}"))
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
	assert.Equal(t, "starter", fix.planOf(t, fix.orgA), "nothing changed")
	_, inGrace := fix.stateOf(t, fix.orgA)
	assert.False(t, inGrace)
}

func TestHandleWebhook_aDriverWithoutWebhooksIsNotFound(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	file, err := billingfile.Open(t.TempDir()+"/usage.jsonl", func() time.Time { return epoch })
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })
	svc, err := billingaccount.New(billingaccount.Deps{
		Provider: file, Store: fix.store.Stores().Billing, Orgs: fix.store.Stores().Organizations, Tx: fix.store, Audit: fix.audit,
		Plans: fix.plans, PlanSetter: fix.orgsvc, Settings: fix.settings, Clock: fix.clock,
	}, billingaccount.Config{})
	require.NoError(t, err)

	_, err = svc.HandleWebhook(t.Context(), http.Header{}, []byte("{}"))

	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestHandleWebhook_paymentFailedStartsTheGraceAndKeepsTheOrganizationSending(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)

	result, err := fix.send(t, event("evt_1", billing.EventPaymentFailed, fix.orgA))

	require.NoError(t, err)
	assert.Equal(t, billingaccount.WebhookResult{EventType: billing.EventPaymentFailed, Outcome: billingaccount.OutcomeApplied}, result)
	state, found := fix.stateOf(t, fix.orgA)
	require.True(t, found)
	assert.Equal(t, model.BillingPaymentState{OrgID: fix.orgA.ID, Status: model.PaymentStateGrace, FailedAt: epoch, PreviousPlan: "starter"}, state)
	assert.Equal(t, "starter", fix.planOf(t, fix.orgA), "the plan is unchanged during the grace period")
	assert.Contains(t, fix.actions(t, fix.orgA), billingaccount.ActionPaymentFailed, "the organization sees it in its own audit log")
}

func TestHandleWebhook_aSecondFailureDoesNotRestartTheGraceClock(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.send(t, event("evt_1", billing.EventPaymentFailed, fix.orgA))
	require.NoError(t, err)
	fix.clock.Advance(3 * day)

	result, err := fix.send(t, event("evt_2", billing.EventPaymentFailed, fix.orgA))

	require.NoError(t, err)
	assert.Equal(t, billingaccount.OutcomeUnchanged, result.Outcome)
	state, _ := fix.stateOf(t, fix.orgA)
	assert.Equal(t, epoch, state.FailedAt)
}

func TestHandleWebhook_anInvoiceWithNetTermsCountsFromItsDueDate(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	due := epoch.Add(30 * day)
	failed := event("evt_1", billing.EventPaymentFailed, fix.orgA)
	failed.DueAt = due
	_, err := fix.send(t, failed)
	require.NoError(t, err)

	state, found := fix.stateOf(t, fix.orgA)

	require.True(t, found)
	assert.Equal(t, due, state.FailedAt, "the failure counts from the due date, not from the notice")

	t.Run("a due date already past counts from now", func(t *testing.T) {
		t.Parallel()
		other := newFixture(t)
		overdue := event("evt_9", billing.EventPaymentFailed, other.orgA)
		overdue.DueAt = epoch.Add(-5 * day)
		_, err := other.send(t, overdue)
		require.NoError(t, err)
		state, _ := other.stateOf(t, other.orgA)
		assert.Equal(t, epoch, state.FailedAt)
	})
}

func TestHandleWebhook_aReplayedEventIsAppliedOnce(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	body := event("evt_1", billing.EventPlanChanged, fix.orgA)
	body.Plan = "growth"
	_, err := fix.send(t, body)
	require.NoError(t, err)
	staff, err := fix.orgsvc.SetPlan(t.Context(), fix.orgA.ID, "admin", "starter", "req")
	require.NoError(t, err)
	require.Equal(t, "starter", staff.Plan)

	replayed, err := fix.send(t, body)

	require.NoError(t, err)
	assert.Equal(t, billingaccount.OutcomeDuplicate, replayed.Outcome)
	assert.Equal(t, "starter", fix.planOf(t, fix.orgA), "a replay must not undo what happened after the event")
}

func TestHandleWebhook_paymentRecoveredEndsTheGrace(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.send(t, event("evt_1", billing.EventPaymentFailed, fix.orgA))
	require.NoError(t, err)

	result, err := fix.send(t, event("evt_2", billing.EventPaymentRecovered, fix.orgA))

	require.NoError(t, err)
	assert.Equal(t, billingaccount.OutcomeApplied, result.Outcome)
	_, found := fix.stateOf(t, fix.orgA)
	assert.False(t, found)
	assert.Equal(t, "starter", fix.planOf(t, fix.orgA))
	assert.Contains(t, fix.actions(t, fix.orgA), billingaccount.ActionPaymentRecovered)
}

func TestHandleWebhook_recoveryWithNothingFailingChangesNothing(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)

	result, err := fix.send(t, event("evt_1", billing.EventPaymentRecovered, fix.orgA))

	require.NoError(t, err)
	assert.Equal(t, billingaccount.OutcomeUnchanged, result.Outcome)
	assert.Equal(t, "starter", fix.planOf(t, fix.orgA))
}

func TestHandleWebhook_aPendingPaymentNeverPausesSendingOrStartsTheGrace(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)

	result, err := fix.send(t, event("evt_1", billing.EventPaymentPending, fix.orgA))

	require.NoError(t, err)
	assert.Equal(t, billingaccount.OutcomePending, result.Outcome)
	_, found := fix.stateOf(t, fix.orgA)
	assert.False(t, found)
	assert.Equal(t, "starter", fix.planOf(t, fix.orgA))

	t.Run("and it does not end a grace period that is running", func(t *testing.T) {
		t.Parallel()
		other := newFixture(t)
		_, err := other.send(t, event("evt_1", billing.EventPaymentFailed, other.orgA))
		require.NoError(t, err)
		_, err = other.send(t, event("evt_2", billing.EventPaymentPending, other.orgA))
		require.NoError(t, err)
		_, found := other.stateOf(t, other.orgA)
		assert.True(t, found, "a bank debit that is still processing does not clear the failure")
	})
}

func TestHandleWebhook_planChanges(t *testing.T) {
	t.Parallel()
	changed := func(org model.Organization, planName string) memoryEvent {
		body := event("evt_x", billing.EventPlanChanged, org)
		body.Plan = planName
		return body
	}
	tests := map[string]struct {
		body     func(fix *fixture) memoryEvent
		wantPlan string
		outcome  string
	}{
		"a price of another plan moves the organization": {func(fix *fixture) memoryEvent { return changed(fix.orgA, "growth") }, "growth", billingaccount.OutcomeApplied},
		"the plan it is on already":                      {func(fix *fixture) memoryEvent { return changed(fix.orgA, "starter") }, "starter", billingaccount.OutcomeUnchanged},
		"a price that names no plan":                     {func(fix *fixture) memoryEvent { return changed(fix.orgA, "") }, "starter", billingaccount.OutcomeUnknownPrice},
		"a plan the catalog does not have":               {func(fix *fixture) memoryEvent { return changed(fix.orgA, "platinum") }, "starter", billingaccount.OutcomeUnknownPrice},
		"never the restricted plan by a price":           {func(fix *fixture) memoryEvent { return changed(fix.orgA, "restricted") }, "starter", billingaccount.OutcomeUnknownPrice},
		"the end of the subscription":                    {func(fix *fixture) memoryEvent { return event("evt_x", billing.EventPlanEnded, fix.orgA) }, "free", billingaccount.OutcomeApplied},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t)

			result, err := fix.send(t, tc.body(fix))

			require.NoError(t, err)
			assert.Equal(t, tc.outcome, result.Outcome)
			assert.Equal(t, tc.wantPlan, fix.planOf(t, fix.orgA))
		})
	}
}

func TestHandleWebhook_aPlanChangeWhileRestrictedIsRememberedNotApplied(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.send(t, event("evt_1", billing.EventPaymentFailed, fix.orgA))
	require.NoError(t, err)
	fix.clock.Advance(8 * day)
	_, err = fix.svc.CheckGrace(t.Context())
	require.NoError(t, err)
	require.Equal(t, "restricted", fix.planOf(t, fix.orgA))

	upgrade := event("evt_2", billing.EventPlanChanged, fix.orgA)
	upgrade.Plan = "growth"
	_, err = fix.send(t, upgrade)
	require.NoError(t, err)

	assert.Equal(t, "restricted", fix.planOf(t, fix.orgA), "an unpaid organization is not upgraded")
	state, _ := fix.stateOf(t, fix.orgA)
	assert.Equal(t, "growth", state.PreviousPlan)

	_, err = fix.send(t, event("evt_3", billing.EventPaymentRecovered, fix.orgA))
	require.NoError(t, err)
	assert.Equal(t, "growth", fix.planOf(t, fix.orgA), "paying gives the plan the customer chose")
}

func TestHandleWebhook_aPlanChangeDuringGraceUpdatesThePlanToRestore(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.send(t, event("evt_1", billing.EventPaymentFailed, fix.orgA))
	require.NoError(t, err)

	downgrade := event("evt_2", billing.EventPlanChanged, fix.orgA)
	downgrade.Plan = "growth"
	_, err = fix.send(t, downgrade)
	require.NoError(t, err)

	state, found := fix.stateOf(t, fix.orgA)
	require.True(t, found)
	assert.Equal(t, "growth", state.PreviousPlan)
	assert.Equal(t, "growth", fix.planOf(t, fix.orgA))
}

func TestHandleWebhook_theEndOfASubscriptionWhileRestrictedKeepsTheRestriction(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.send(t, event("evt_1", billing.EventPaymentFailed, fix.orgA))
	require.NoError(t, err)
	fix.clock.Advance(8 * day)
	_, err = fix.svc.CheckGrace(t.Context())
	require.NoError(t, err)

	_, err = fix.send(t, event("evt_2", billing.EventPlanEnded, fix.orgA))
	require.NoError(t, err)

	assert.Equal(t, "restricted", fix.planOf(t, fix.orgA))
	state, _ := fix.stateOf(t, fix.orgA)
	assert.Equal(t, "free", state.PreviousPlan, "paying later returns the organization to the default plan")
}

func TestHandleWebhook_eventsThatChangeNothing(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	tests := map[string]struct {
		body    memoryEvent
		outcome string
	}{
		"an event the core has no use for": {event("evt_1", "customer.created", fix.orgA), billingaccount.OutcomeIgnored},
		"an event that names no customer":  {memoryEvent{ID: "evt_2", Type: billing.EventPaymentFailed}, billingaccount.OutcomeNoCustomer},
		"a customer no organization has":   {memoryEvent{ID: "evt_3", Type: billing.EventPaymentFailed, Customer: "cus_stranger"}, billingaccount.OutcomeUnknownCustomer},
	}
	for name, tc := range tests {
		result, err := fix.send(t, tc.body)
		require.NoError(t, err, name)
		assert.Equal(t, tc.outcome, result.Outcome, name)
	}
	_, inGrace := fix.stateOf(t, fix.orgA)
	assert.False(t, inGrace)
}

func TestHandleWebhook_anEventForOneOrganizationNeverChangesAnother(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)

	_, err := fix.send(t, event("evt_1", billing.EventPaymentFailed, fix.orgA))
	require.NoError(t, err)
	change := event("evt_2", billing.EventPlanChanged, fix.orgA)
	change.Plan = "growth"
	_, err = fix.send(t, change)
	require.NoError(t, err)
	fix.clock.Advance(30 * day)
	_, err = fix.svc.CheckGrace(t.Context())
	require.NoError(t, err)

	assert.Equal(t, "restricted", fix.planOf(t, fix.orgA))
	assert.Equal(t, "starter", fix.planOf(t, fix.orgB), "organization B was never named by an event")
	_, found := fix.stateOf(t, fix.orgB)
	assert.False(t, found)
	assert.Empty(t, fix.actions(t, fix.orgB), "and its audit log holds nothing")

	t.Run("a customer reference maps to the organization that owns it, whatever else the event says", func(t *testing.T) {
		t.Parallel()
		other := newFixture(t)
		body := event("evt_1", billing.EventPaymentFailed, other.orgB)
		_, err := other.send(t, body)
		require.NoError(t, err)
		_, aFound := other.stateOf(t, other.orgA)
		_, bFound := other.stateOf(t, other.orgB)
		assert.False(t, aFound)
		assert.True(t, bFound)
	})
}

func TestHandleWebhook_aFailedChangeIsNotRememberedSoTheProviderRetries(t *testing.T) {
	t.Parallel()
	broken := errors.New("store down")
	fix := newFixture(t, func(opts *options) { opts.planSetter = failingPlanSetter{err: broken} })
	change := event("evt_1", billing.EventPlanChanged, fix.orgA)
	change.Plan = "growth"

	_, err := fix.send(t, change)

	require.ErrorIs(t, err, broken)
	seen, err := fix.store.Stores().Billing.HasBillingEvent(t.Context(), "memory", "evt_1")
	require.NoError(t, err)
	assert.False(t, seen, "an event that was not applied must be applied when the provider sends it again")
	assert.Equal(t, "starter", fix.planOf(t, fix.orgA))
}

func TestHandleWebhook_aStaleRestrictedStateDoesNotBlockANewFailure(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	// A recovery that crashed after giving the plan back and before deleting
	// the state leaves a restricted state on an organization that is not
	// restricted.
	require.NoError(t, fix.store.Stores().Billing.PutBillingPaymentState(t.Context(), fix.orgA.ID, model.BillingPaymentState{
		Status: model.PaymentStateRestricted, FailedAt: epoch.Add(-40 * day), RestrictedAt: epoch.Add(-33 * day), PreviousPlan: "starter",
	}))

	result, err := fix.send(t, event("evt_1", billing.EventPaymentFailed, fix.orgA))

	require.NoError(t, err)
	assert.Equal(t, billingaccount.OutcomeApplied, result.Outcome)
	state, _ := fix.stateOf(t, fix.orgA)
	assert.Equal(t, model.PaymentStateGrace, state.Status)
	assert.Equal(t, epoch, state.FailedAt)
}
