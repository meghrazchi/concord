package app_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/billing"
	billingmemory "github.com/meghrazchi/concord/internal/billing/memory"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

func TestCreditsConfigValidation(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		interval time.Duration
		valid    bool
	}{
		"the default":       {0, true},
		"one minute":        {time.Minute, true},
		"five minutes":      {5 * time.Minute, true},
		"negative":          {-1, false},
		"under a minute":    {30 * time.Second, false},
		"over five minutes": {6 * time.Minute, false},
	} {
		cfg := memoryConfig()
		cfg.TransportDriver = "smtp"
		cfg.CreditsInterval = tc.interval
		err := cfg.Validate()
		if tc.valid {
			require.NoError(t, err, name)
			continue
		}
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "CONCORD_CREDITS_INTERVAL", name)
	}
}

// TestCreditsEndToEnd gives the seeded organization a staff gift through
// AdminService, buys credits through the billing webhook and reads the
// ledger back through CreditService, with the credit loop running.
func TestCreditsEndToEnd(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.AdminToken = testAdminToken
	cfg.BillingDriver = app.BillingDriverMemory
	cfg.StripeWebhookSecret = testWebhookSecret
	cfg.BillingReturnURL = "https://console.example/billing"
	core, _ := wired(t, cfg)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	require.Contains(t, core.LoopNames(), "credit ledger")
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	seeded, err := core.Credentials.Authenticate(t.Context(), seedKey)
	require.NoError(t, err)

	admin := corev1connect.NewAdminServiceClient(srv.Client(), srv.URL)
	grant := connect.NewRequest(&corev1.GrantCreditRequest{
		OrgId: string(seeded.OrgID), Amount: 1500, Reason: "Welcome gift", Ticket: "SUP-1", IdempotencyKey: "welcome", StaffId: "staff_ada",
	})
	grant.Header().Set("Authorization", "Bearer "+testAdminToken)
	granted, err := admin.GrantCredit(t.Context(), grant)
	require.NoError(t, err)
	assert.True(t, granted.Msg.GetCreated())
	tenantGrant := connect.NewRequest(&corev1.GrantCreditRequest{OrgId: string(seeded.OrgID), Amount: 1, Reason: "x", Ticket: "T", IdempotencyKey: "k", StaffId: "s"})
	tenantGrant.Header().Set("Authorization", "Bearer "+seedKey)
	_, err = admin.GrantCredit(t.Context(), tenantGrant)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "an organization key never writes credits")

	billingClient := corev1connect.NewBillingServiceClient(srv.Client(), srv.URL)
	page, err := billingClient.CreateCreditCheckoutSession(t.Context(), bearer(&corev1.CreateCreditCheckoutSessionRequest{Amount: 5000}))
	require.NoError(t, err)
	customer := strings.TrimSuffix(strings.TrimPrefix(page.Msg.GetUrl(), "https://checkout.memory.invalid/"), "/credits")
	require.NotEqual(t, page.Msg.GetUrl(), customer)
	_, err = billingClient.CreateCreditCheckoutSession(t.Context(), bearer(&corev1.CreateCreditCheckoutSessionRequest{Amount: 1}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "an amount under the catalog minimum")

	send := func(webhook billingmemory.WebhookBody) {
		body, marshalErr := json.Marshal(webhook)
		require.NoError(t, marshalErr)
		header := http.Header{billingmemory.SignatureHeader: {billing.SignHMAC([]byte(testWebhookSecret), body)}}
		_, handleErr := core.BillingAccount.HandleWebhook(t.Context(), header, body)
		require.NoError(t, handleErr)
	}
	send(billingmemory.WebhookBody{ID: "evt_pending", Type: billing.EventPaymentPending, Customer: customer, PaymentID: "pi_1", Amount: 5000, Currency: "usd"})
	send(billingmemory.WebhookBody{ID: "evt_paid", Type: billing.EventCreditPurchased, Customer: customer, PaymentID: "pi_1", Amount: 5000, Currency: "usd"})
	send(billingmemory.WebhookBody{ID: "evt_paid_again", Type: billing.EventCreditPurchased, Customer: customer, PaymentID: "pi_1", Amount: 5000, Currency: "usd"})

	credits := corev1connect.NewCreditServiceClient(srv.Client(), srv.URL)
	got, err := credits.GetCredits(t.Context(), bearer(&corev1.GetCreditsRequest{}))
	require.NoError(t, err)
	assert.Equal(t, int64(6500), got.Msg.GetBalance(), "the gift and one purchase; the pending payment and the repeated payment added nothing")

	send(billingmemory.WebhookBody{ID: "evt_refund", Type: billing.EventCreditPurchaseReversed, Customer: customer, PaymentID: "pi_1"})
	listed, err := credits.ListCreditLedger(t.Context(), bearer(&corev1.ListCreditLedgerRequest{}))
	require.NoError(t, err)
	require.Len(t, listed.Msg.GetEntries(), 3)
	assert.Equal(t, "reversal", listed.Msg.GetEntries()[0].GetKind())
	assert.Equal(t, int64(1500), listed.Msg.GetEntries()[0].GetBalanceAfter())

	result, err := core.Credits.CheckLedgers(t.Context())
	require.NoError(t, err)
	assert.True(t, result.Healthy(), "every ledger row balances and every staff entry has its audit row")
}
