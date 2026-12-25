package stripe_test

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/billing/billingtest"
	"github.com/meghrazchi/concord/internal/billing/stripe"
	"github.com/meghrazchi/concord/internal/billing/stripe/stripetest"
)

const webhookSecret = "whsec_current"

var fixedNow = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

func plansByProduct(productID string) (string, bool) {
	plan, ok := map[string]string{"concord_starter": "starter", "concord_growth": "growth"}[productID]
	return plan, ok
}

func newDriver(t *testing.T, fake *stripetest.Server, secrets ...string) *stripe.Provider {
	t.Helper()
	if len(secrets) == 0 {
		secrets = []string{webhookSecret}
	}
	driver, err := stripe.New(stripe.Config{
		APIKey: stripetest.APIKey, WebhookSecrets: secrets, PlanForProduct: plansByProduct, BaseURL: fake.URL,
		HTTPClient: fake.Client(), Now: func() time.Time { return fixedNow },
	})
	require.NoError(t, err)
	return driver
}

func signedHeader(secret string, at time.Time, body []byte) http.Header {
	return http.Header{stripe.SignatureHeader: {"t=" + strconv.FormatInt(at.Unix(), 10) + ",v1=" + stripe.SignPayload(secret, at.Unix(), body)}}
}

func TestContract(t *testing.T) {
	t.Parallel()
	fake := stripetest.New(t)
	billingtest.Run(t, newDriver(t, fake), fake.MeterEventKeys)
}

func TestHostedPagesContract(t *testing.T) {
	t.Parallel()
	fake, _, _ := fakeWithStarterPrices(t)
	billingtest.RunHostedPages(t, newDriver(t, fake), func(plan string, methods []string) {
		// The contract names catalog methods; the dashboard edit works on Stripe types.
		var on []string
		for _, method := range methods {
			switch method {
			case "card":
				on = append(on, "card", "apple_pay", "google_pay", "link")
			default:
				on = append(on, method)
			}
		}
		fake.ChangeConfiguration(plan, on)
	})
}

func TestWebhookContract(t *testing.T) {
	t.Parallel()
	fake := stripetest.New(t)
	billingtest.RunWebhooks(t, newDriver(t, fake), billingtest.WebhookFixture{
		Body: stripeEvent,
		Sign: func(body []byte) http.Header { return signedHeader(webhookSecret, fixedNow, body) },
	})
}

// stripeEvent builds the Stripe event that must map to spec.Kind.
func stripeEvent(spec billingtest.EventSpec) []byte {
	object := map[string]any{"customer": spec.CustomerRef}
	eventType := "customer.created"
	switch spec.Kind {
	case billing.EventPaymentFailed:
		eventType = "invoice.payment_failed"
		if !spec.DueAt.IsZero() {
			object["collection_method"], object["due_date"] = "send_invoice", spec.DueAt.Unix()
		}
	case billing.EventPaymentRecovered:
		eventType = "invoice.paid"
	case billing.EventPaymentPending:
		eventType = "payment_intent.processing"
	case billing.EventPlanChanged:
		eventType = "customer.subscription.updated"
		object["status"] = "active"
		object["items"] = map[string]any{"data": []any{map[string]any{"price": map[string]any{"product": "concord_" + spec.Plan}}}}
	case billing.EventPlanEnded:
		eventType = "customer.subscription.deleted"
	}
	return stripetest.EventBody(spec.ID, eventType, object)
}

func TestNewRefusesBadConfiguration(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]stripe.Config{
		"no key":          {},
		"blank key":       {APIKey: "  "},
		"relative url":    {APIKey: "k", BaseURL: "/v1"},
		"non-http scheme": {APIKey: "k", BaseURL: "ftp://api.example"},
	} {
		_, err := stripe.New(cfg)
		require.Error(t, err, name)
	}
	driver, err := stripe.New(stripe.Config{APIKey: "k"})
	require.NoError(t, err)
	assert.Equal(t, "stripe", driver.Name())
}

func TestSyncCustomer(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("sends only the organization ID, the name and the billing contact", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		driver := newDriver(t, fake)

		ref, err := driver.SyncCustomer(ctx, billing.Customer{OrgID: "org_a", DisplayName: "Acme", BillingContact: "owner@acme.example"})

		require.NoError(t, err)
		assert.Equal(t, []stripetest.Customer{{ID: ref, Name: "Acme", Email: "owner@acme.example", OrgID: "org_a"}}, fake.Customers())
		create := fake.Requests()[1]
		assert.Equal(t, "/v1/customers", create.Path)
		assert.Equal(t, "concord-customer-org_a", create.Header.Get("Idempotency-Key"))
		assert.ElementsMatch(t, []string{"name", "email", "metadata[concord_org_id]"}, keys(create.Form))
	})

	t.Run("updates the customer it finds by metadata instead of creating another", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		driver := newDriver(t, fake)
		first, err := driver.SyncCustomer(ctx, billing.Customer{OrgID: "org_a", DisplayName: "Acme", BillingContact: "owner@acme.example"})
		require.NoError(t, err)

		second, err := driver.SyncCustomer(ctx, billing.Customer{OrgID: "org_a", DisplayName: "Acme Inc"})

		require.NoError(t, err)
		assert.Equal(t, first, second)
		require.Len(t, fake.Customers(), 1)
		assert.Equal(t, "Acme Inc", fake.Customers()[0].Name)
		assert.Equal(t, "owner@acme.example", fake.Customers()[0].Email, "an empty contact must not erase the stored one")
	})

	t.Run("updates the existing reference without searching", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		driver := newDriver(t, fake)
		ref, err := driver.SyncCustomer(ctx, billing.Customer{OrgID: "org_a", DisplayName: "Acme"})
		require.NoError(t, err)
		before := len(fake.Requests())

		again, err := driver.SyncCustomer(ctx, billing.Customer{OrgID: "org_a", DisplayName: "Acme 2", ExistingRef: ref})

		require.NoError(t, err)
		assert.Equal(t, ref, again)
		assert.Len(t, fake.Requests(), before+1, "one update, no search")
	})

	t.Run("refuses an organization ID that could alter the search query", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		driver := newDriver(t, fake)
		for _, orgID := range []string{"", "org'a", "org a", "org\":x", string(make([]byte, 65))} {
			_, err := driver.SyncCustomer(ctx, billing.Customer{OrgID: orgID, DisplayName: "x"})
			require.Error(t, err, "%q", orgID)
		}
		assert.Empty(t, fake.Requests())
	})
}

func TestReportUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fake := stripetest.New(t)
	driver := newDriver(t, fake)
	record := billing.UsageRecord{
		IdempotencyKey: "org_a:2026-12-01:recipients_accepted:r2", CustomerRef: "cus_9",
		Day: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Metric: billing.MetricRecipientsAccepted, Quantity: 40, Revision: 2,
	}

	require.NoError(t, driver.ReportUsage(ctx, record))
	require.NoError(t, driver.ReportUsage(ctx, record))

	event := fake.MeterEvent(record.IdempotencyKey)
	assert.Equal(t, "concord_recipients_accepted", event.Get("event_name"))
	assert.Equal(t, "cus_9", event.Get("payload[stripe_customer_id]"))
	assert.Equal(t, "40", event.Get("payload[value]"))
	assert.Equal(t, strconv.FormatInt(time.Date(2026, 12, 1, 23, 59, 59, 0, time.UTC).Unix(), 10), event.Get("timestamp"))
	for _, request := range fake.Requests() {
		assert.Equal(t, record.IdempotencyKey, request.Header.Get("Idempotency-Key"), "the ledger key is Stripe's idempotency key")
		assert.Equal(t, stripe.DefaultAPIVersion, request.Header.Get("Stripe-Version"))
	}

	t.Run("refuses a metric that has no meter", func(t *testing.T) {
		other := record
		other.Metric = "storage_bytes"
		assert.Error(t, driver.ReportUsage(ctx, other))
	})
}

func TestStripeFailuresAreClassifiedWithoutQuotingStripe(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	record := billing.UsageRecord{
		IdempotencyKey: "k1", CustomerRef: "cus_1", Day: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Metric: billing.MetricRecipientsAccepted, Quantity: 1, Revision: 1,
	}

	t.Run("a rate limit and a server error are temporary", func(t *testing.T) {
		t.Parallel()
		for _, status := range []int{http.StatusTooManyRequests, http.StatusBadGateway} {
			fake := stripetest.New(t)
			fake.FailNext("/v1/billing/meter_events", status, 1)
			err := newDriver(t, fake).ReportUsage(ctx, record)
			assert.ErrorIs(t, err, billing.ErrTemporary, "status %d", status)
		}
	})

	t.Run("a refusal is permanent and its message, which can hold customer data, is dropped", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		driver, err := stripe.New(stripe.Config{APIKey: "sk_wrong", BaseURL: fake.URL, HTTPClient: fake.Client()})
		require.NoError(t, err)

		err = driver.ReportUsage(ctx, record)

		require.Error(t, err)
		require.NotErrorIs(t, err, billing.ErrTemporary)
		var apiErr *stripe.APIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusUnauthorized, apiErr.Status)
		assert.Equal(t, "api_key_invalid", apiErr.Code)
		assert.NotContains(t, err.Error(), "ada@example.test")
		assert.NotContains(t, err.Error(), "sk_wrong")
	})

	t.Run("an unreachable Stripe is temporary", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		driver := newDriver(t, fake)
		fake.Close()
		assert.ErrorIs(t, driver.ReportUsage(ctx, record), billing.ErrTemporary)
	})
}

func keys(form map[string][]string) []string {
	out := make([]string, 0, len(form))
	for key := range form {
		out = append(out, key)
	}
	return out
}

type answering struct{ driver *stripe.Provider }

// newAnswering returns a driver whose every request is answered with body.
func newAnswering(t *testing.T, body string) answering {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	driver, err := stripe.New(stripe.Config{APIKey: stripetest.APIKey, BaseURL: server.URL, HTTPClient: server.Client()})
	require.NoError(t, err)
	return answering{driver: driver}
}

func TestCreditBalanceContract(t *testing.T) {
	t.Parallel()
	billingtest.RunCreditBalances(t, newDriver(t, stripetest.New(t)))
}

func TestCreditStateReadsStripeSigns(t *testing.T) {
	t.Parallel()
	fake := stripetest.New(t)
	driver := newDriver(t, fake)
	fake.AddBalanceTransaction("cus_1", stripetest.BalanceTransaction{Type: "adjustment", Amount: -900, Currency: "usd"})
	fake.AddBalanceTransaction("cus_1", stripetest.BalanceTransaction{Type: "applied_to_invoice", Amount: 700, Currency: "usd", Invoice: "in_1"})
	fake.AddBalanceTransaction("cus_1", stripetest.BalanceTransaction{Type: "unapplied_from_invoice", Amount: -700, Currency: "usd", Invoice: "in_1"})
	fake.AddBalanceTransaction("cus_1", stripetest.BalanceTransaction{Type: "invoice_too_small", Amount: 40, Currency: "usd"})

	state, err := driver.CreditState(t.Context(), "cus_1")
	require.NoError(t, err)
	assert.Equal(t, int64(860), state.Credit)
	require.Len(t, state.Changes, 4)
	assert.Equal(t, billing.BalanceApplied, state.Changes[1].Kind)
	assert.Equal(t, int64(-700), state.Changes[1].Amount)
	assert.Equal(t, "in_1", state.Changes[1].InvoiceID)
	assert.Equal(t, billing.BalanceUnapplied, state.Changes[2].Kind)
	assert.Equal(t, billing.BalanceOther, state.Changes[3].Kind)

	_, err = driver.CreditState(t.Context(), "")
	require.Error(t, err)
	fake.FailNext("/v1/customers/cus_1/balance_transactions", 500, 1)
	_, err = driver.CreditState(t.Context(), "cus_1")
	require.ErrorIs(t, err, billing.ErrTemporary)
}
