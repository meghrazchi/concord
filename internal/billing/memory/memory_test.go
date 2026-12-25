package memory_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/billing/billingtest"
	"github.com/meghrazchi/concord/internal/billing/memory"
)

func TestContract(t *testing.T) {
	t.Parallel()
	p := memory.New()
	billingtest.Run(t, p, func() []string {
		keys := make([]string, 0, 4)
		for _, r := range p.Reported() {
			keys = append(keys, r.IdempotencyKey)
		}
		return keys
	})
}

func TestWebhookContract(t *testing.T) {
	t.Parallel()
	const secret = "memory-secret"
	billingtest.RunWebhooks(t, memory.New().WithWebhookSecret(secret), billingtest.WebhookFixture{
		Body: func(spec billingtest.EventSpec) []byte {
			body, err := json.Marshal(memory.WebhookBody{ID: spec.ID, Type: spec.Kind, Customer: spec.CustomerRef, Plan: spec.Plan, DueAt: spec.DueAt})
			require.NoError(t, err)
			return body
		},
		Sign: func(body []byte) http.Header {
			return http.Header{memory.SignatureHeader: {billing.SignHMAC([]byte(secret), body)}}
		},
	})
}

func TestHostedPagesContract(t *testing.T) {
	t.Parallel()
	p := memory.New()
	billingtest.RunHostedPages(t, p, p.ChangeConfiguration)
}

func TestNoWebhooksWithoutASecret(t *testing.T) {
	t.Parallel()
	_, err := memory.New().HandleWebhook(context.Background(), nil, nil)
	assert.ErrorIs(t, err, billing.ErrUnsupported)
}

func TestMalformedSignedWebhookIsRefused(t *testing.T) {
	t.Parallel()
	p := memory.New().WithWebhookSecret("s")
	body := []byte(`{"type":"payment_failed"}`)
	_, err := p.HandleWebhook(context.Background(), http.Header{memory.SignatureHeader: {billing.SignHMAC([]byte("s"), body)}}, body)
	assert.ErrorIs(t, err, billing.ErrInvalidSignature, "an event without an ID cannot be deduplicated")
}

func TestSyncCustomerKeepsTheBillingContactOfTheLastSync(t *testing.T) {
	t.Parallel()
	p := memory.New()
	ref, err := p.SyncCustomer(context.Background(), billing.Customer{OrgID: "org_a", DisplayName: "A", BillingContact: "one@example.test"})
	require.NoError(t, err)
	_, err = p.SyncCustomer(context.Background(), billing.Customer{OrgID: "org_a", DisplayName: "A", BillingContact: "two@example.test"})
	require.NoError(t, err)
	assert.Equal(t, "two@example.test", p.Contact(ref))
}

func TestCreditPurchaseWebhookAndCheckout(t *testing.T) {
	t.Parallel()
	const secret = "s3cret"
	provider := memory.New().WithWebhookSecret(secret)
	body, err := json.Marshal(memory.WebhookBody{
		ID: "evt_1", Type: billing.EventCreditPurchased, Customer: "cus_1", PaymentID: "pi_1", Amount: 900, Currency: "usd",
	})
	require.NoError(t, err)
	header := http.Header{memory.SignatureHeader: []string{billing.SignHMAC([]byte(secret), body)}}
	event, err := provider.HandleWebhook(t.Context(), header, body)
	require.NoError(t, err)
	assert.Equal(t, billing.Event{
		ID: "evt_1", Type: billing.EventCreditPurchased, CustomerRef: "cus_1", PaymentID: "pi_1", Amount: 900, Currency: "usd",
	}, event)

	request := billing.CreditCheckoutRequest{CustomerRef: "cus_1", Amount: 900, Currency: "usd", PaymentMethods: []string{"card"}}
	url, err := provider.CreateCreditCheckoutURL(t.Context(), request)
	require.NoError(t, err)
	assert.Contains(t, url, "cus_1")
	assert.Equal(t, []billing.CreditCheckoutRequest{request}, provider.CreditCheckouts())
	_, err = provider.CreateCreditCheckoutURL(t.Context(), billing.CreditCheckoutRequest{})
	require.Error(t, err)
	provider.FailWith(billing.ErrTemporary)
	_, err = provider.CreateCreditCheckoutURL(t.Context(), request)
	require.ErrorIs(t, err, billing.ErrTemporary)
}

func TestCreditBalanceContract(t *testing.T) {
	t.Parallel()
	billingtest.RunCreditBalances(t, memory.New())
}
