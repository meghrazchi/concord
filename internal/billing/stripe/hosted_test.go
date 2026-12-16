package stripe_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/billing/stripe"
	"github.com/meghrazchi/concord/internal/billing/stripe/stripetest"
)

func syncStarter(t *testing.T, driver *stripe.Provider, methods ...string) {
	t.Helper()
	_, err := driver.SyncPaymentMethods(t.Context(), []billing.PaymentMethodConfig{{Plan: "starter", Methods: methods}}, false)
	require.NoError(t, err)
}

func TestCheckout(t *testing.T) {
	t.Parallel()
	request := billing.CheckoutRequest{
		CustomerRef: "cus_1", Plan: "starter", PriceID: "price_starter", UsagePriceID: "price_starter_usage",
		SuccessURL: "https://app.example/billing?checkout=success", CancelURL: "https://app.example/billing?checkout=cancel",
	}
	lastForm := func(fake *stripetest.Server) map[string][]string {
		requests := fake.Requests()
		return requests[len(requests)-1].Form
	}

	t.Run("a subscription with the plan's payment method configuration", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		driver := newDriver(t, fake)
		syncStarter(t, driver, "card")

		url, err := driver.CreateCheckoutURL(t.Context(), request)

		require.NoError(t, err)
		assert.Equal(t, "https://checkout.stripe.test/c/pay/1", url)
		form := lastForm(fake)
		assert.Equal(t, []string{"subscription"}, form["mode"])
		assert.Equal(t, []string{"cus_1"}, form["customer"])
		assert.Equal(t, []string{"price_starter"}, form["line_items[0][price]"])
		assert.Equal(t, []string{"price_starter_usage"}, form["line_items[1][price]"])
		assert.NotEmpty(t, form["payment_method_configuration"])
		assert.Empty(t, form["payment_method_types[0]"], "the plan's configuration decides, nothing is passed per organization")
	})

	t.Run("an organization with its own methods passes them explicitly", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		driver := newDriver(t, fake)
		override := request
		override.PaymentMethods = []string{"card", "sepa_debit", "bank_transfer", "invoice"}

		_, err := driver.CreateCheckoutURL(t.Context(), override)

		require.NoError(t, err)
		form := lastForm(fake)
		assert.Equal(t, []string{"card"}, form["payment_method_types[0]"])
		assert.Equal(t, []string{"sepa_debit"}, form["payment_method_types[1]"])
		assert.Equal(t, []string{"customer_balance"}, form["payment_method_types[2]"])
		assert.Empty(t, form["payment_method_types[3]"], "an invoice with net terms is not paid on a checkout page")
		assert.Equal(t, []string{"bank_transfer"}, form["payment_method_options[customer_balance][funding_type]"])
		assert.Empty(t, form["payment_method_configuration"])
	})

	t.Run("refuses an organization whose methods cannot be paid on a checkout page", func(t *testing.T) {
		t.Parallel()
		driver := newDriver(t, stripetest.New(t))
		invoiceOnly := request
		invoiceOnly.PaymentMethods = []string{"invoice"}
		_, err := driver.CreateCheckoutURL(t.Context(), invoiceOnly)
		require.Error(t, err)
		unknown := request
		unknown.PaymentMethods = []string{"carrier_pigeon"}
		_, err = driver.CreateCheckoutURL(t.Context(), unknown)
		assert.Error(t, err)
	})

	t.Run("a plan with no configuration asks for a sync", func(t *testing.T) {
		t.Parallel()
		driver := newDriver(t, stripetest.New(t))
		_, err := driver.CreateCheckoutURL(t.Context(), request)
		assert.ErrorIs(t, err, billing.ErrNotConfigured)
	})

	t.Run("refuses a request without return URLs", func(t *testing.T) {
		t.Parallel()
		driver := newDriver(t, stripetest.New(t))
		missing := request
		missing.SuccessURL = ""
		_, err := driver.CreateCheckoutURL(t.Context(), missing)
		assert.Error(t, err)
	})
}

func TestHostedURLsAreHTTPSOnly(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]string{"http": "http://evil.example/x", "javascript": "javascript:alert(1)", "empty": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := newAnswering(t, `{"url":"`+answer+`"}`)
			_, err := server.driver.CreatePortalURL(t.Context(), "cus_1", "https://app.example/b")
			assert.Error(t, err)
		})
	}
}

func TestPortal(t *testing.T) {
	t.Parallel()
	fake := stripetest.New(t)
	driver := newDriver(t, fake)

	url, err := driver.CreatePortalURL(t.Context(), "cus_7", "https://app.example/billing")

	require.NoError(t, err)
	assert.Equal(t, "https://billing.stripe.test/p/session/cus_7", url)
	_, err = driver.CreatePortalURL(t.Context(), "", "https://app.example/billing")
	require.Error(t, err)
	_, err = driver.CreatePortalURL(t.Context(), "cus_7", "")
	assert.Error(t, err)
}

func TestSyncPaymentMethods(t *testing.T) {
	t.Parallel()

	t.Run("creates one configuration per plan and switches the Stripe types the methods name", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		driver := newDriver(t, fake)
		fake.AddForeignConfiguration("dashboard default")

		drift, err := driver.SyncPaymentMethods(t.Context(), []billing.PaymentMethodConfig{
			{Plan: "starter", Methods: []string{"card"}},
			{Plan: "growth", Methods: []string{"card", "sepa_debit", "paypal", "invoice"}},
			{Plan: "scale", Methods: []string{"card", "us_bank_account", "bank_transfer"}},
		}, false)

		require.NoError(t, err)
		assert.Len(t, drift, 3)
		starter := fake.Configuration("starter")
		assert.Equal(t, "on", starter["card"])
		assert.Equal(t, "on", starter["apple_pay"], "the wallets ride on card")
		assert.Equal(t, "off", starter["sepa_debit"])
		growth := fake.Configuration("growth")
		assert.Equal(t, "on", growth["sepa_debit"])
		assert.Equal(t, "on", growth["paypal"])
		assert.Equal(t, "off", growth["customer_balance"])
		scale := fake.Configuration("scale")
		assert.Equal(t, "on", scale["customer_balance"])
		assert.Equal(t, "on", scale["us_bank_account"])
	})

	t.Run("reports a dashboard edit as drift and changes only the types that differ", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		driver := newDriver(t, fake)
		syncStarter(t, driver, "card")
		fake.ChangeConfiguration("starter", []string{"card", "apple_pay", "google_pay", "link", "paypal"})
		before := len(fake.Requests())

		dry, err := driver.SyncPaymentMethods(t.Context(), []billing.PaymentMethodConfig{{Plan: "starter", Methods: []string{"card"}}}, true)

		require.NoError(t, err)
		assert.Equal(t, []billing.Drift{{Plan: "starter", Kind: billing.DriftChanged, Detail: "paypal: want off, have on"}}, dry)
		for _, request := range fake.Requests()[before:] {
			assert.Equal(t, http.MethodGet, request.Method, "a dry run only reads")
		}
		assert.Equal(t, "on", fake.Configuration("starter")["paypal"])

		_, err = driver.SyncPaymentMethods(t.Context(), []billing.PaymentMethodConfig{{Plan: "starter", Methods: []string{"card"}}}, false)
		require.NoError(t, err)
		assert.Equal(t, "off", fake.Configuration("starter")["paypal"])
	})

	t.Run("an invoice-only plan turns every type off", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		driver := newDriver(t, fake)
		syncStarter(t, driver, "invoice")
		for stripeType, preference := range fake.Configuration("starter") {
			assert.Equal(t, "off", preference, stripeType)
		}
	})

	t.Run("a failure at Stripe is returned with the drift found so far", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		fake.FailNext("/v1/payment_method_configurations", http.StatusBadGateway, 1)
		_, err := newDriver(t, fake).SyncPaymentMethods(t.Context(), []billing.PaymentMethodConfig{{Plan: "starter", Methods: []string{"card"}}}, true)
		assert.ErrorIs(t, err, billing.ErrTemporary)
	})
}

func TestCreditCheckout(t *testing.T) {
	t.Parallel()
	request := billing.CreditCheckoutRequest{
		CustomerRef: "cus_1", Amount: 5000, Currency: "usd", PaymentMethods: []string{"card", "sepa_debit"},
		SuccessURL: "https://app.example.test/ok", CancelURL: "https://app.example.test/cancel",
	}
	fake := stripetest.New(t)
	driver := newDriver(t, fake)
	url, err := driver.CreateCreditCheckoutURL(t.Context(), request)
	require.NoError(t, err)
	assert.Contains(t, url, "https://checkout.stripe.test/")
	var form map[string][]string
	for _, recorded := range fake.Requests() {
		if recorded.Path == "/v1/checkout/sessions" {
			form = recorded.Form
		}
	}
	require.NotNil(t, form)
	assert.Equal(t, []string{"payment"}, form["mode"])
	assert.Equal(t, []string{"5000"}, form["line_items[0][price_data][unit_amount]"])
	assert.Equal(t, []string{"credit_purchase"}, form["payment_intent_data[metadata][concord_purpose]"], "the webhook tells a credit purchase by this")
	assert.Equal(t, []string{"card"}, form["payment_method_types[0]"])
	assert.Equal(t, []string{"sepa_debit"}, form["payment_method_types[1]"])

	for name, mutate := range map[string]func(*billing.CreditCheckoutRequest){
		"no customer":  func(r *billing.CreditCheckoutRequest) { r.CustomerRef = "" },
		"no amount":    func(r *billing.CreditCheckoutRequest) { r.Amount = 0 },
		"no currency":  func(r *billing.CreditCheckoutRequest) { r.Currency = "" },
		"no return":    func(r *billing.CreditCheckoutRequest) { r.SuccessURL = "" },
		"no methods":   func(r *billing.CreditCheckoutRequest) { r.PaymentMethods = nil },
		"invoice only": func(r *billing.CreditCheckoutRequest) { r.PaymentMethods = []string{"invoice"} },
	} {
		bad := request
		mutate(&bad)
		_, err := driver.CreateCreditCheckoutURL(t.Context(), bad)
		require.Error(t, err, name)
	}
}
