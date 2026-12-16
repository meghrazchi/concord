package billingaccount_test

import (
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
	billingfile "github.com/meghrazchi/concord/internal/billing/file"
	"github.com/meghrazchi/concord/internal/core/billingaccount"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func principalOf(org model.Organization, scopes ...model.Scope) model.Principal {
	return model.Principal{OrgID: org.ID, CredentialID: "cred_billing", Kind: model.CredentialLive, Scopes: scopes}
}

func billingWriter(org model.Organization) model.Principal {
	return principalOf(org, model.ScopeBillingWrite)
}

var staffAda = settings.Staff{ID: "staff_ada", Role: settings.StaffAdmin}

func rejectedWith(t *testing.T, err error, want reason.Reason) {
	t.Helper()
	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, want, rejection.Reason)
}

func TestCreateCheckout_opensTheProviderPageForTheCallersOrganization(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)

	url, err := fix.svc.CreateCheckout(t.Context(), billingWriter(fix.orgB), billingaccount.CheckoutInput{Plan: "starter"})

	require.NoError(t, err)
	assert.Equal(t, "https://checkout.memory.invalid/"+customerOf(fix.orgB)+"/starter", url)
	checkouts := fix.provider.Checkouts()
	require.Len(t, checkouts, 1)
	assert.Equal(t, billing.CheckoutRequest{
		CustomerRef: customerOf(fix.orgB), Plan: "starter", PriceKey: "concord_starter_monthly_v1", UsagePriceKey: "concord_starter_usage_v1",
		SuccessURL: returnURL + "?checkout=success", CancelURL: returnURL + "?checkout=cancel",
	}, checkouts[0], "the plan's own configuration decides the methods, so none are passed")
	assert.Contains(t, fix.actions(t, fix.orgB), billingaccount.ActionCheckoutPrefix+"starter")
	assert.NotContains(t, fix.actions(t, fix.orgA), billingaccount.ActionCheckoutPrefix+"starter", "the other organization's log is untouched")
}

func TestCreateCheckout_picksThePriceOfTheInterval(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)

	_, err := fix.svc.CreateCheckout(t.Context(), billingWriter(fix.orgA), billingaccount.CheckoutInput{Plan: "starter", Interval: plan.IntervalYearly})
	require.NoError(t, err)
	_, err = fix.svc.CreateCheckout(t.Context(), billingWriter(fix.orgA), billingaccount.CheckoutInput{Plan: "growth", Interval: plan.IntervalYearly})

	rejectedWith(t, err, reason.PlanNotPurchasable)
	assert.Equal(t, "concord_starter_yearly_v1", fix.provider.Checkouts()[0].PriceKey)
}

func TestCreateCheckout_refusesWhatItCannotSell(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		principal func(*fixture) model.Principal
		input     billingaccount.CheckoutInput
		check     func(*testing.T, error)
	}{
		"no organization": {
			func(*fixture) model.Principal { return model.Principal{Scopes: []model.Scope{model.ScopeBillingWrite}} },
			billingaccount.CheckoutInput{Plan: "starter"},
			func(t *testing.T, err error) {
				t.Helper()
				require.ErrorIs(t, err, model.ErrUnauthenticated)
			},
		},
		"without the billing scope": {
			func(fix *fixture) model.Principal { return principalOf(fix.orgA, model.ScopeSendTx) },
			billingaccount.CheckoutInput{Plan: "starter"},
			func(t *testing.T, err error) {
				t.Helper()
				require.ErrorIs(t, err, model.ErrPermissionDenied)
			},
		},
		"an unknown plan": {
			func(fix *fixture) model.Principal { return billingWriter(fix.orgA) },
			billingaccount.CheckoutInput{Plan: "platinum"},
			func(t *testing.T, err error) {
				t.Helper()
				require.ErrorIs(t, err, model.ErrInvalid)
			},
		},
		"the default plan": {
			func(fix *fixture) model.Principal { return billingWriter(fix.orgA) },
			billingaccount.CheckoutInput{Plan: "free"},
			func(t *testing.T, err error) {
				t.Helper()
				rejectedWith(t, err, reason.PlanNotPurchasable)
			},
		},
		"the restricted plan": {
			func(fix *fixture) model.Principal { return billingWriter(fix.orgA) },
			billingaccount.CheckoutInput{Plan: "restricted"},
			func(t *testing.T, err error) {
				t.Helper()
				rejectedWith(t, err, reason.PlanNotPurchasable)
			},
		},
		"an unknown interval": {
			func(fix *fixture) model.Principal { return billingWriter(fix.orgA) },
			billingaccount.CheckoutInput{Plan: "starter", Interval: "weekly"},
			func(t *testing.T, err error) {
				t.Helper()
				require.ErrorIs(t, err, model.ErrInvalid)
			},
		},
		"a plan paid by invoice only": {
			func(fix *fixture) model.Principal { return billingWriter(fix.orgA) },
			billingaccount.CheckoutInput{Plan: "scale"},
			func(t *testing.T, err error) {
				t.Helper()
				rejectedWith(t, err, reason.BillingByInvoice)
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t)

			_, err := fix.svc.CreateCheckout(t.Context(), tc.principal(fix), tc.input)

			tc.check(t, err)
			assert.Empty(t, fix.provider.Checkouts(), "the provider was never asked")
		})
	}
}

func TestCreateCheckout_aStaffOverrideOfTheMethodsIsPassedExplicitly(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.settings.SetOverride(t.Context(), staffAda, settings.OverrideInput{
		OrgID: fix.orgA.ID, Key: settings.KeyPaymentMethods, Value: []string{"card", "invoice"}, Reason: "negotiated terms", Ticket: "SUP-1",
	})
	require.NoError(t, err)

	_, err = fix.svc.CreateCheckout(t.Context(), billingWriter(fix.orgA), billingaccount.CheckoutInput{Plan: "growth"})
	require.NoError(t, err)
	_, err = fix.svc.CreateCheckout(t.Context(), billingWriter(fix.orgB), billingaccount.CheckoutInput{Plan: "growth"})
	require.NoError(t, err)

	checkouts := fix.provider.Checkouts()
	require.Len(t, checkouts, 2)
	assert.Equal(t, []string{"card", "invoice"}, checkouts[0].PaymentMethods, "the override holds for its organization")
	assert.Empty(t, checkouts[1].PaymentMethods, "another organization keeps the plan's configuration")
}

func TestCreateCheckout_anOverrideToInvoiceOnlyIsByInvoice(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.settings.SetOverride(t.Context(), staffAda, settings.OverrideInput{
		OrgID: fix.orgA.ID, Key: settings.KeyPaymentMethods, Value: []string{"invoice"}, Reason: "enterprise", Ticket: "SUP-2",
	})
	require.NoError(t, err)

	_, err = fix.svc.CreateCheckout(t.Context(), billingWriter(fix.orgA), billingaccount.CheckoutInput{Plan: "starter"})

	rejectedWith(t, err, reason.BillingByInvoice)
}

func TestCreateCheckout_theBillingContactGoesOnlyToTheProvider(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)

	_, err := fix.svc.CreateCheckout(t.Context(), billingWriter(fix.orgA), billingaccount.CheckoutInput{Plan: "starter"})

	require.NoError(t, err)
	assert.Equal(t, "owner-a@example.test", fix.provider.Contact(customerOf(fix.orgA)))
	assert.Empty(t, fix.provider.Contact(customerOf(fix.orgB)))
	for _, action := range fix.actions(t, fix.orgA) {
		assert.NotContains(t, action, "@")
	}
}

func TestCreateCheckout_createsTheCustomerOnFirstUse(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	fresh := fix.newOrg(t, "fresh", "free", fix.newUser(t, "fresh@example.test"))

	_, err := fix.svc.CreateCheckout(t.Context(), billingWriter(fresh), billingaccount.CheckoutInput{Plan: "starter"})

	require.NoError(t, err)
	ref, err := fix.store.Stores().Billing.GetBillingCustomer(t.Context(), fresh.ID)
	require.NoError(t, err)
	assert.NotEmpty(t, ref)
	assert.Equal(t, ref, fix.provider.Checkouts()[0].CustomerRef)
}

func TestCreateCheckout_failuresOfTheProvider(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		failure error
		want    error
	}{
		"a temporary failure": {billing.ErrTemporary, model.ErrUnavailable},
		"not configured yet":  {billing.ErrNotConfigured, model.ErrUnavailable},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t)
			fix.provider.FailWith(tc.failure)

			_, checkoutErr := fix.svc.CreateCheckout(t.Context(), billingWriter(fix.orgA), billingaccount.CheckoutInput{Plan: "starter"})
			_, portalErr := fix.svc.CreatePortal(t.Context(), billingWriter(fix.orgA))

			require.ErrorIs(t, checkoutErr, tc.want)
			require.ErrorIs(t, portalErr, tc.want)
			assert.NotContains(t, fix.actions(t, fix.orgA), billingaccount.ActionPortal, "no page was opened, so nothing is audited")
		})
	}
	t.Run("another failure is not retried by the caller", func(t *testing.T) {
		t.Parallel()
		fix := newFixture(t)
		fix.provider.FailWith(errors.New("refused"))

		_, err := fix.svc.CreateCheckout(t.Context(), billingWriter(fix.orgA), billingaccount.CheckoutInput{Plan: "starter"})

		require.Error(t, err)
		assert.NotErrorIs(t, err, model.ErrUnavailable)
	})
}

func TestCreatePortal(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)

	url, err := fix.svc.CreatePortal(t.Context(), billingWriter(fix.orgB))

	require.NoError(t, err)
	assert.Equal(t, "https://portal.memory.invalid/"+customerOf(fix.orgB), url)
	assert.Contains(t, fix.actions(t, fix.orgB), billingaccount.ActionPortal)
	assert.NotContains(t, fix.actions(t, fix.orgA), billingaccount.ActionPortal)

	_, err = fix.svc.CreatePortal(t.Context(), principalOf(fix.orgA))
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = fix.svc.CreatePortal(t.Context(), model.Principal{Scopes: []model.Scope{model.ScopeBillingWrite}})
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestHostedPages_areNotEnabledWithoutAReturnURLOrADriverThatHasThem(t *testing.T) {
	t.Parallel()
	t.Run("no return url", func(t *testing.T) {
		t.Parallel()
		empty := ""
		fix := newFixture(t, func(opts *options) { opts.returnURL = &empty })

		_, checkoutErr := fix.svc.CreateCheckout(t.Context(), billingWriter(fix.orgA), billingaccount.CheckoutInput{Plan: "starter"})
		_, portalErr := fix.svc.CreatePortal(t.Context(), billingWriter(fix.orgA))

		rejectedWith(t, checkoutErr, reason.BillingNotEnabled)
		rejectedWith(t, portalErr, reason.BillingNotEnabled)
	})
	t.Run("a driver without hosted pages", func(t *testing.T) {
		t.Parallel()
		fix := newFixture(t)
		file, err := billingfile.Open(t.TempDir()+"/usage.jsonl", fix.clock.Now)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, file.Close()) })
		svc, err := billingaccount.New(billingaccount.Deps{
			Provider: file, Store: fix.store.Stores().Billing, Orgs: fix.store.Stores().Organizations, Tx: fix.store, Audit: fix.audit,
			Plans: fix.plans, PlanSetter: fix.orgsvc, Settings: fix.settings, Clock: fix.clock,
		}, billingaccount.Config{ReturnURL: returnURL})
		require.NoError(t, err)

		_, err = svc.CreateCheckout(t.Context(), billingWriter(fix.orgA), billingaccount.CheckoutInput{Plan: "starter"})
		rejectedWith(t, err, reason.BillingNotEnabled)
		_, err = svc.SyncPaymentMethods(t.Context(), false)
		rejectedWith(t, err, reason.BillingNotEnabled)
		drift, err := svc.CheckPaymentMethods(t.Context())
		require.NoError(t, err)
		assert.Empty(t, drift, "there is nothing to compare")
	})
}

func TestSyncPaymentMethods_reportsDriftAndAppliesIt(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)

	dry, err := fix.svc.SyncPaymentMethods(t.Context(), true)
	require.NoError(t, err)
	assert.False(t, dry.Applied)
	assert.Len(t, dry.Drift, 3, "starter, growth and scale have no configuration yet; free and restricted are never sold")
	again, err := fix.svc.SyncPaymentMethods(t.Context(), true)
	require.NoError(t, err)
	assert.Len(t, again.Drift, 3, "a dry run changes nothing")

	applied, err := fix.svc.SyncPaymentMethods(t.Context(), false)
	require.NoError(t, err)
	assert.True(t, applied.Applied)
	assert.Len(t, applied.Drift, 3)
	clean, err := fix.svc.SyncPaymentMethods(t.Context(), true)
	require.NoError(t, err)
	assert.Empty(t, clean.Drift)

	fix.provider.ChangeConfiguration("growth", []string{"card"})
	changed, err := fix.svc.SyncPaymentMethods(t.Context(), true)
	require.NoError(t, err)
	require.Len(t, changed.Drift, 1)
	assert.Equal(t, billing.Drift{Plan: "growth", Kind: billing.DriftChanged, Detail: changed.Drift[0].Detail}, changed.Drift[0])
}

func TestSyncPaymentMethods_followsTheCatalog(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.svc.SyncPaymentMethods(t.Context(), false)
	require.NoError(t, err)

	// starter has no list of its own, so the platform default (card) is its configuration.
	fix.provider.ChangeConfiguration("starter", []string{"card"})
	clean, err := fix.svc.SyncPaymentMethods(t.Context(), true)
	require.NoError(t, err)
	assert.Empty(t, clean.Drift)
}

func TestSyncPaymentMethods_providerFailure(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	fix.provider.FailWith(billing.ErrTemporary)

	_, err := fix.svc.SyncPaymentMethods(t.Context(), false)

	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestSyncPaymentMethods_aBrokenCatalogReadSyncsNothing(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, func(opts *options) { opts.settings = brokenSettings{} })

	_, err := fix.svc.SyncPaymentMethods(t.Context(), false)

	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestCheckPaymentMethods_recordsTheDrift(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fix := newFixture(t)

		drift, err := fix.svc.CheckPaymentMethods(t.Context())
		require.NoError(t, err)
		assert.Len(t, drift, 3)

		_, err = fix.svc.SyncPaymentMethods(t.Context(), false)
		require.NoError(t, err)
		drift, err = fix.svc.CheckPaymentMethods(t.Context())
		require.NoError(t, err)
		assert.Empty(t, drift)

		fix.provider.FailWith(billing.ErrTemporary)
		_, err = fix.svc.CheckPaymentMethods(t.Context())
		require.ErrorIs(t, err, model.ErrUnavailable)
	})
}

func TestSyncPrices_sendsTheCatalogsPricesAndReportsDrift(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)

	dry, err := fix.svc.SyncPrices(t.Context(), true)
	require.NoError(t, err)
	keys := make([]string, 0, len(dry))
	for _, drift := range dry {
		assert.Equal(t, billing.DriftMissing, drift.Kind)
		keys = append(keys, strings.TrimPrefix(drift.Detail, "price "))
	}
	assert.ElementsMatch(t, []string{
		"concord_starter_monthly_v1", "concord_starter_yearly_v1", "concord_starter_usage_v1", "concord_growth_monthly_v1", "concord_scale_monthly_v1",
	}, keys, "every bought plan's prices and the usage price; free and restricted have none")

	applied, err := fix.svc.SyncPrices(t.Context(), false)
	require.NoError(t, err)
	assert.Len(t, applied, 5)
	clean, err := fix.svc.SyncPrices(t.Context(), true)
	require.NoError(t, err)
	assert.Empty(t, clean, "a second sync changes nothing")
}

func TestSyncPrices_reportsAProviderFailure(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	fix.provider.FailWith(errors.New("provider down"))

	_, err := fix.svc.SyncPrices(t.Context(), false)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "sync prices")
}
