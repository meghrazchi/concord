package concord

import (
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBillingClient(t *testing.T) {
	t.Parallel()
	var bodies []string
	client, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, _ := io.ReadAll(r.Body)
		bodies = append(bodies, r.Method+" "+r.URL.Path+" "+string(payload))
		switch {
		case r.URL.Path == "/v1/billing/checkout" && string(payload) == `{"plan":"scale"}`:
			problemJSON(w, 409, "BILLING_BY_INVOICE", "invoice terms only")
		case r.URL.Path == "/v1/billing/checkout" && string(payload) == `{"plan":"free"}`:
			problemJSON(w, 422, "PLAN_NOT_PURCHASABLE", "not sold")
		case r.URL.Path == "/v1/billing/checkout":
			writeJSON(w, 200, BillingSession{URL: "https://pay.example/checkout"})
		case r.URL.Path == "/v1/billing/portal":
			writeJSON(w, 200, BillingSession{URL: "https://pay.example/portal"})
		default:
			problemJSON(w, 404, "NOT_FOUND", "nope")
		}
	}))
	ctx := t.Context()

	session, err := client.CreateCheckout(ctx, &CheckoutRequest{Plan: "growth", Interval: IntervalYearly})
	require.NoError(t, err)
	assert.Equal(t, "https://pay.example/checkout", session.URL)
	assert.Equal(t, `POST /v1/billing/checkout {"plan":"growth","interval":"yearly"}`, bodies[0])

	_, err = client.CreateCheckout(ctx, &CheckoutRequest{Plan: "scale"})
	require.ErrorIs(t, err, ErrBillingByInvoice)
	_, err = client.CreateCheckout(ctx, &CheckoutRequest{Plan: "free"})
	require.ErrorIs(t, err, ErrPlanNotPurchasable)
	_, err = client.CreateCheckout(ctx, nil)
	require.Error(t, err)
	_, err = client.CreateCheckout(ctx, &CheckoutRequest{})
	require.Error(t, err)

	portal, err := client.CreatePortal(ctx)
	require.NoError(t, err)
	assert.Equal(t, "https://pay.example/portal", portal.URL)
	assert.Equal(t, "POST /v1/billing/portal ", bodies[len(bodies)-1])
}
