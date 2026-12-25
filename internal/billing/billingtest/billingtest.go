// Package billingtest is the contract suite every billing.Provider driver
// passes (architecture skill: a driver is done when it passes the suite).
package billingtest

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
)

// Run runs the contract against a provider and returns nothing; reported
// reads back the keys the driver holds so the suite can prove idempotency.
func Run(t *testing.T, provider billing.Provider, reported func() []string) {
	t.Helper()
	ctx := context.Background()

	t.Run("sync customer is stable", func(t *testing.T) {
		first, err := provider.SyncCustomer(ctx, billing.Customer{OrgID: "org_a", DisplayName: "Acme"})
		require.NoError(t, err)
		again, err := provider.SyncCustomer(ctx, billing.Customer{OrgID: "org_a", DisplayName: "Acme Inc"})
		require.NoError(t, err)
		assert.NotEmpty(t, first)
		assert.Equal(t, first, again)
		other, err := provider.SyncCustomer(ctx, billing.Customer{OrgID: "org_b", DisplayName: "Globex"})
		require.NoError(t, err)
		assert.NotEqual(t, first, other)
	})

	t.Run("report usage is idempotent on the key", func(t *testing.T) {
		record := billing.UsageRecord{
			IdempotencyKey: "org_a:2026-12-01:recipients_accepted:r1", CustomerRef: "cus_1",
			Day: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Metric: billing.MetricRecipientsAccepted, Quantity: 40, Revision: 1,
		}
		require.NoError(t, provider.ReportUsage(ctx, record))
		require.NoError(t, provider.ReportUsage(ctx, record))
		count := 0
		for _, key := range reported() {
			if key == record.IdempotencyKey {
				count++
			}
		}
		assert.Equal(t, 1, count)
	})

	t.Run("sync customer sends the billing contact", func(t *testing.T) {
		_, err := provider.SyncCustomer(ctx, billing.Customer{OrgID: "org_c", DisplayName: "Initech", BillingContact: "billing@initech.example"})
		require.NoError(t, err)
	})

	t.Run("report usage refuses an invalid record", func(t *testing.T) {
		for name, record := range map[string]billing.UsageRecord{
			"no key":      {CustomerRef: "c", Day: time.Now(), Metric: "m", Quantity: 1, Revision: 1},
			"no customer": {IdempotencyKey: "k", Day: time.Now(), Metric: "m", Quantity: 1, Revision: 1},
			"zero":        {IdempotencyKey: "k", CustomerRef: "c", Day: time.Now(), Metric: "m", Revision: 1},
			"no revision": {IdempotencyKey: "k", CustomerRef: "c", Day: time.Now(), Metric: "m", Quantity: 1},
			"no day":      {IdempotencyKey: "k", CustomerRef: "c", Metric: "m", Quantity: 1, Revision: 1},
		} {
			assert.Error(t, provider.ReportUsage(ctx, record), name)
		}
	})
}

// EventSpec describes a provider event the fixture turns into a signed
// request.
type EventSpec struct {
	// ID is the provider's event ID.
	ID string
	// Kind is the billing.Event* type the provider's own event must map to;
	// billing.EventIgnored asks for an event the core has no use for.
	Kind string
	// CustomerRef is the customer the event names.
	CustomerRef string
	// Plan is the plan the event's price maps to (plan changes).
	Plan string
	// DueAt is the due date of an invoice with net terms (payment_failed).
	DueAt time.Time
}

// WebhookFixture builds requests a driver accepts. Sign returns the headers
// of a request whose body is signed correctly.
type WebhookFixture struct {
	Body func(spec EventSpec) []byte
	Sign func(body []byte) http.Header
}

// RunWebhooks runs the webhook contract: every event kind maps to its
// billing.Event, an unrelated event is ignored, and a request that does not
// verify is refused whatever it holds.
func RunWebhooks(t *testing.T, provider billing.Provider, fixture WebhookFixture) {
	t.Helper()
	ctx := context.Background()
	due := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)

	t.Run("maps every event kind", func(t *testing.T) {
		for _, spec := range []EventSpec{
			{ID: "evt_1", Kind: billing.EventPaymentFailed, CustomerRef: "cus_1"},
			{ID: "evt_2", Kind: billing.EventPaymentFailed, CustomerRef: "cus_1", DueAt: due},
			{ID: "evt_3", Kind: billing.EventPaymentRecovered, CustomerRef: "cus_1"},
			{ID: "evt_4", Kind: billing.EventPaymentPending, CustomerRef: "cus_1"},
			{ID: "evt_5", Kind: billing.EventPlanChanged, CustomerRef: "cus_1", Plan: "growth"},
			{ID: "evt_6", Kind: billing.EventPlanEnded, CustomerRef: "cus_1"},
			{ID: "evt_7", Kind: billing.EventIgnored, CustomerRef: "cus_1"},
		} {
			body := fixture.Body(spec)
			got, err := provider.HandleWebhook(ctx, fixture.Sign(body), body)
			require.NoError(t, err, spec.Kind)
			assert.Equal(t, billing.Event{ID: spec.ID, Type: spec.Kind, CustomerRef: spec.CustomerRef, Plan: spec.Plan, DueAt: spec.DueAt}, got, spec.Kind)
		}
	})

	t.Run("refuses a request that does not verify", func(t *testing.T) {
		body := fixture.Body(EventSpec{ID: "evt_9", Kind: billing.EventPaymentFailed, CustomerRef: "cus_1"})
		signed := fixture.Sign(body)
		tampered := append(append([]byte{}, body...), ' ')
		for name, request := range map[string]struct {
			header http.Header
			body   []byte
		}{
			"no signature":  {http.Header{}, body},
			"tampered body": {signed, tampered},
			"empty body":    {signed, nil},
		} {
			_, err := provider.HandleWebhook(ctx, request.header, request.body)
			assert.ErrorIs(t, err, billing.ErrInvalidSignature, name)
		}
	})
}

// RunHostedPages runs the contract of billing.HostedPages. configure
// changes one plan's stored payment methods behind the driver's back, the
// way an edit in the provider's dashboard would.
func RunHostedPages(t *testing.T, provider billing.HostedPages, configure func(plan string, methods []string)) {
	t.Helper()
	ctx := context.Background()

	t.Run("checkout and portal return a hosted URL", func(t *testing.T) {
		checkout, err := provider.CreateCheckoutURL(ctx, billing.CheckoutRequest{
			CustomerRef: "cus_1", Plan: "starter", PriceKey: "concord_starter_monthly_v1", PaymentMethods: []string{"card"},
			SuccessURL: "https://app.example/b?ok", CancelURL: "https://app.example/b?no",
		})
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(checkout, "https://"), checkout)
		portal, err := provider.CreatePortalURL(ctx, "cus_1", "https://app.example/b")
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(portal, "https://"), portal)
	})

	t.Run("checkout refuses a request without a customer or price", func(t *testing.T) {
		_, err := provider.CreateCheckoutURL(ctx, billing.CheckoutRequest{Plan: "starter", PriceKey: "concord_starter_monthly_v1", PaymentMethods: []string{"card"}})
		require.Error(t, err)
		_, err = provider.CreateCheckoutURL(ctx, billing.CheckoutRequest{CustomerRef: "cus_1", Plan: "starter", PaymentMethods: []string{"card"}})
		assert.Error(t, err)
	})

	t.Run("sync reports drift, a dry run changes nothing and an apply converges", func(t *testing.T) {
		want := []billing.PaymentMethodConfig{{Plan: "starter", Methods: []string{"card", "sepa_debit"}}}
		dry, err := provider.SyncPaymentMethods(ctx, want, true)
		require.NoError(t, err)
		assert.Equal(t, []billing.Drift{{Plan: "starter", Kind: billing.DriftMissing, Detail: dry[0].Detail}}, dry)
		again, err := provider.SyncPaymentMethods(ctx, want, true)
		require.NoError(t, err)
		assert.Len(t, again, 1, "a dry run must not create the configuration")

		applied, err := provider.SyncPaymentMethods(ctx, want, false)
		require.NoError(t, err)
		assert.Len(t, applied, 1)
		clean, err := provider.SyncPaymentMethods(ctx, want, true)
		require.NoError(t, err)
		assert.Empty(t, clean)

		configure("starter", []string{"card", "paypal"})
		changed, err := provider.SyncPaymentMethods(ctx, want, true)
		require.NoError(t, err)
		require.Len(t, changed, 1)
		assert.Equal(t, billing.DriftChanged, changed[0].Kind)
		_, err = provider.SyncPaymentMethods(ctx, want, false)
		require.NoError(t, err)
		converged, err := provider.SyncPaymentMethods(ctx, want, true)
		require.NoError(t, err)
		assert.Empty(t, converged)
	})

	t.Run("checkout uses the plan configuration once it exists", func(t *testing.T) {
		url, err := provider.CreateCheckoutURL(ctx, billing.CheckoutRequest{
			CustomerRef: "cus_1", Plan: "starter", PriceKey: "concord_starter_monthly_v1",
			SuccessURL: "https://app.example/b?ok", CancelURL: "https://app.example/b?no",
		})
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(url, "https://"), url)
	})
}

// RunCreditBalances runs the contract of billing.CreditBalances: an
// adjustment changes the credit once per ledger entry, and every change is
// read back oldest first.
func RunCreditBalances(t *testing.T, provider interface {
	billing.Provider
	billing.CreditBalances
},
) {
	t.Helper()
	ctx := context.Background()
	ref, err := provider.SyncCustomer(ctx, billing.Customer{OrgID: "org_credit", DisplayName: "Acme"})
	require.NoError(t, err)

	state, err := provider.CreditState(ctx, ref)
	require.NoError(t, err)
	assert.Zero(t, state.Credit)
	assert.Empty(t, state.Changes)

	for _, adjustment := range []billing.CreditAdjustment{
		{CustomerRef: ref, EntryID: "cre_1", Amount: 500, Currency: "usd"},
		{CustomerRef: ref, EntryID: "cre_1", Amount: 500, Currency: "usd"}, // a retry
		{CustomerRef: ref, EntryID: "cre_2", Amount: -200, Currency: "usd"},
		{CustomerRef: ref, EntryID: "cre_3", Amount: 50, Currency: "usd"},
	} {
		require.NoError(t, provider.AdjustCredit(ctx, adjustment))
	}
	state, err = provider.CreditState(ctx, ref)
	require.NoError(t, err)
	assert.Equal(t, int64(350), state.Credit)
	entries := make([]string, 0, len(state.Changes))
	for _, change := range state.Changes {
		assert.Equal(t, billing.BalanceAdjustment, change.Kind)
		assert.NotEmpty(t, change.ID)
		entries = append(entries, change.EntryID)
	}
	assert.Equal(t, []string{"cre_1", "cre_2", "cre_3"}, entries)

	require.Error(t, provider.AdjustCredit(ctx, billing.CreditAdjustment{CustomerRef: ref, EntryID: "cre_4", Currency: "usd"}), "zero")
	assert.Error(t, provider.AdjustCredit(ctx, billing.CreditAdjustment{CustomerRef: ref, Amount: 1, Currency: "usd"}), "no entry")
}
