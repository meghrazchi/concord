package billingaccount_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/core/billingaccount"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

var errStoreDown = errors.New("store down")

// flakyBillingStore fails the named operations and passes the rest on.
type flakyBillingStore struct {
	ports.BillingStore
	failHas, failRecord, failList, failGetState bool
}

func (f flakyBillingStore) HasBillingEvent(ctx context.Context, provider, eventID string) (bool, error) {
	if f.failHas {
		return false, errStoreDown
	}
	return f.BillingStore.HasBillingEvent(ctx, provider, eventID)
}

func (f flakyBillingStore) RecordBillingEvent(ctx context.Context, provider, eventID string, receivedAt time.Time) (bool, error) {
	if f.failRecord {
		return false, errStoreDown
	}
	return f.BillingStore.RecordBillingEvent(ctx, provider, eventID, receivedAt)
}

func (f flakyBillingStore) ListBillingPaymentStates(ctx context.Context, status string, after model.OrgID, limit int) ([]model.BillingPaymentState, error) {
	if f.failList {
		return nil, errStoreDown
	}
	return f.BillingStore.ListBillingPaymentStates(ctx, status, after, limit)
}

func (f flakyBillingStore) GetBillingPaymentState(ctx context.Context, orgID model.OrgID) (model.BillingPaymentState, error) {
	if f.failGetState {
		return model.BillingPaymentState{}, errStoreDown
	}
	return f.BillingStore.GetBillingPaymentState(ctx, orgID)
}

func (fix *fixture) serviceWith(t *testing.T, store ports.BillingStore, members billingaccount.MemberLister) *billingaccount.Service {
	t.Helper()
	svc, err := billingaccount.New(billingaccount.Deps{
		Provider: fix.provider, Store: store, Orgs: fix.store.Stores().Organizations, Tx: fix.store, Audit: fix.audit,
		Plans: fix.plans, PlanSetter: fix.orgsvc, Settings: fix.settings, Members: members, Clock: fix.clock,
	}, billingaccount.Config{ReturnURL: returnURL})
	require.NoError(t, err)
	return svc
}

func TestHandleWebhook_aFailingStoreIsAnErrorTheProviderRetries(t *testing.T) {
	t.Parallel()
	tests := map[string]flakyBillingStore{
		"the replay check fails":        {failHas: true},
		"the event cannot be recorded":  {failRecord: true},
		"the payment state cannot read": {failGetState: true},
	}
	for name, flaky := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t)
			flaky.BillingStore = fix.store.Stores().Billing
			svc := fix.serviceWith(t, flaky, nil)
			raw := event("evt_1", billing.EventPlanChanged, fix.orgA)
			raw.Plan = "growth"

			_, err := sendTo(t, svc, raw)

			require.ErrorIs(t, err, errStoreDown)
		})
	}
}

func TestCheckGrace_aFailingListIsAnError(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	svc := fix.serviceWith(t, flakyBillingStore{BillingStore: fix.store.Stores().Billing, failList: true}, nil)

	_, err := svc.CheckGrace(t.Context())

	require.ErrorIs(t, err, errStoreDown)
}

// membersStub answers ListMembers with a fixed page or error.
type membersStub struct {
	page model.Page[model.Membership]
	err  error
}

func (m membersStub) ListMembers(context.Context, model.OrgID, model.PageRequest) (model.Page[model.Membership], error) {
	return m.page, m.err
}

func TestCreateCheckout_withoutABillingContactStillWorks(t *testing.T) {
	t.Parallel()
	tests := map[string]billingaccount.MemberLister{
		"no member lister":              nil,
		"the lookup fails":              membersStub{err: errStoreDown},
		"the organization has no owner": membersStub{page: model.Page[model.Membership]{Items: []model.Membership{{Role: model.RoleAdmin, Email: "admin@example.test"}}}},
	}
	for name, members := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t)
			svc := fix.serviceWith(t, fix.store.Stores().Billing, members)

			_, err := svc.CreateCheckout(t.Context(), billingWriter(fix.orgA), billingaccount.CheckoutInput{Plan: "starter"})

			require.NoError(t, err)
			assert.Empty(t, fix.provider.Contact(customerOf(fix.orgA)), "no address is guessed")
		})
	}
}

func TestCreateCheckout_aBrokenSettingsReadIsAnError(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, func(opts *options) { opts.settings = brokenSettings{} })

	_, err := fix.svc.CreateCheckout(t.Context(), billingWriter(fix.orgA), billingaccount.CheckoutInput{Plan: "starter"})

	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Empty(t, fix.provider.Checkouts())
}
