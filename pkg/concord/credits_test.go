package concord

import (
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreditsClient(t *testing.T) {
	t.Parallel()
	var seen []string
	client, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+string(payload))
		switch {
		case r.URL.Path == "/v1/credits":
			_, _ = io.WriteString(w, `{"balance":2500,"currency":"usd","next_expiry_at":"2027-01-16T10:00:00Z","next_expiry_amount":500}`)
		case r.URL.Path == "/v1/credits/ledger":
			_, _ = io.WriteString(w, `{"data":[{"id":"cre_2","kind":"reversal","amount":-500,"balance_after":2500,"currency":"usd","actor_type":"staff","reason":"Granted twice","reverses":"cre_1","expires_at":null,"created_at":"2026-12-16T10:00:00Z"}],"next_cursor":"next"}`)
		case r.URL.Path == "/v1/billing/credits/checkout" && string(payload) == `{"amount":9}`:
			problemJSON(w, 400, "INVALID_ARGUMENT", "below the minimum")
		case r.URL.Path == "/v1/billing/credits/checkout":
			writeJSON(w, 200, BillingSession{URL: "https://pay.example/credits"})
		default:
			problemJSON(w, 404, "NOT_FOUND", "nope")
		}
	}))
	ctx := t.Context()

	credits, err := client.GetCredits(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(2500), credits.Balance)
	assert.Equal(t, "usd", credits.Currency)
	require.NotNil(t, credits.NextExpiryAt)
	assert.Equal(t, 2027, credits.NextExpiryAt.Year())
	assert.Equal(t, int64(500), credits.NextExpiryAmount)

	page, err := client.ListCreditLedger(ctx, &ListOptions{Limit: 5, Cursor: "c"})
	require.NoError(t, err)
	require.Len(t, page.Data, 1)
	assert.Equal(t, CreditKindReversal, page.Data[0].Kind)
	require.NotNil(t, page.Data[0].Reverses)
	assert.Equal(t, "cre_1", *page.Data[0].Reverses)
	assert.Nil(t, page.Data[0].ExpiresAt)
	assert.Equal(t, "GET /v1/credits/ledger?cursor=c&limit=5 ", seen[1])

	session, err := client.CreateCreditCheckout(ctx, &CreditCheckoutRequest{Amount: 5000})
	require.NoError(t, err)
	assert.Equal(t, "https://pay.example/credits", session.URL)
	assert.Equal(t, `POST /v1/billing/credits/checkout {"amount":5000}`, seen[2])
	_, err = client.CreateCreditCheckout(ctx, &CreditCheckoutRequest{Amount: 9})
	require.Error(t, err)
	_, err = client.CreateCreditCheckout(ctx, nil)
	require.Error(t, err)
	_, err = client.CreateCreditCheckout(ctx, &CreditCheckoutRequest{})
	require.Error(t, err)
}
