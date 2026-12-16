package app_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/billing"
	billingmemory "github.com/meghrazchi/concord/internal/billing/memory"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

const (
	testStripeKey     = "sk_test_fake"
	testWebhookSecret = "whsec_fake"
)

func stripeConfig() app.Config {
	cfg := memoryConfig()
	cfg.TransportDriver = "smtp"
	cfg.BillingDriver = app.BillingDriverStripe
	cfg.StripeAPIKey = testStripeKey
	cfg.StripeWebhookSecret = testWebhookSecret
	cfg.BillingReturnURL = "https://console.example/billing"
	return cfg
}

func TestBillingConfigValidation(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		mod  func(*app.Config)
		want string // empty: valid
	}{
		"a valid stripe configuration":       {func(*app.Config) {}, ""},
		"two secrets while rotating":         {func(c *app.Config) { c.StripeWebhookSecret = testWebhookSecret + ", whsec_other" }, ""},
		"no api key":                         {func(c *app.Config) { c.StripeAPIKey = "" }, "CONCORD_STRIPE_API_KEY"},
		"an api key that is not a key":       {func(c *app.Config) { c.StripeAPIKey = "pk_live_publishable" }, "CONCORD_STRIPE_API_KEY"},
		"no webhook secret":                  {func(c *app.Config) { c.StripeWebhookSecret = " , " }, "CONCORD_STRIPE_WEBHOOK_SECRET"},
		"a secret that is not a signing one": {func(c *app.Config) { c.StripeWebhookSecret = testWebhookSecret + ",nonsense" }, "CONCORD_STRIPE_WEBHOOK_SECRET"},
		"a return url over http in prod": {func(c *app.Config) {
			c.Env = config.EnvProd
			c.BillingReturnURL = "http://console.example/billing"
		}, "CONCORD_BILLING_RETURN_URL"},
		"a return url that is not a url":    {func(c *app.Config) { c.BillingReturnURL = "/billing" }, "CONCORD_BILLING_RETURN_URL"},
		"no return url turns the pages off": {func(c *app.Config) { c.BillingReturnURL = "" }, ""},
		"a negative interval":               {func(c *app.Config) { c.BillingAccountInterval = -1 }, "CONCORD_BILLING_ACCOUNT_INTERVAL"},
		"the file driver needs no secrets": {func(c *app.Config) {
			c.BillingDriver, c.StripeAPIKey, c.StripeWebhookSecret = app.BillingDriverFile, "", ""
			c.BillingFilePath = "/tmp/usage.jsonl"
		}, ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := stripeConfig()
			tc.mod(&cfg)

			err := cfg.Validate()

			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), testStripeKey, "a secret never appears in an error")
			assert.NotContains(t, err.Error(), testWebhookSecret)
		})
	}
}

func TestStripeNeedsAPriceForEveryPlanThatIsSold(t *testing.T) {
	t.Parallel()
	cfg := stripeConfig()
	d, err := app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close(t.Context())) })

	_, err = app.Wire(cfg, d, logging.New(io.Discard, logging.Options{}))

	require.Error(t, err, "the shipped catalog has no Stripe price IDs until pricing is decided")
	assert.Contains(t, err.Error(), "stripe_prices")
	assert.NotContains(t, err.Error(), testStripeKey)
}

func TestBillingIsOffUnlessADriverIsSet(t *testing.T) {
	t.Parallel()
	core, _ := wired(t, memoryConfig())

	assert.Nil(t, core.BillingAccount)
	assert.NotContains(t, core.LoopNames(), "billing payment grace")
}

// TestBillingWebhookEndToEnd takes a payment failure from the edge role into
// the core: the signature is checked against the secret, the event starts
// the organization's grace period, and a replay changes nothing.
func TestBillingWebhookEndToEnd(t *testing.T) {
	t.Parallel()
	cfg := edgeConfig()
	cfg.BillingDriver = app.BillingDriverMemory
	cfg.StripeWebhookSecret = testWebhookSecret
	cfg.BillingReturnURL = "https://console.example/billing"
	core, _ := wired(t, cfg)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	require.Contains(t, core.LoopNames(), "billing payment grace")
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)

	billingClient := corev1connect.NewBillingServiceClient(srv.Client(), srv.URL)
	portal, err := billingClient.CreatePortalSession(t.Context(), bearer(&corev1.CreatePortalSessionRequest{}))
	require.NoError(t, err)
	customer := strings.TrimPrefix(portal.Msg.GetUrl(), "https://portal.memory.invalid/")
	require.NotEqual(t, portal.Msg.GetUrl(), customer)

	edge, err := httpapi.NewEdge(httpapi.EdgeOptions{
		CoreURL: srv.URL, Token: testEdgeToken, UnsubscribeHost: "unsub.localhost", HTTPClient: srv.Client(),
		Logger: logging.New(io.Discard, logging.Options{}),
	})
	require.NoError(t, err)
	post := func(body []byte, signature string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/stripe", strings.NewReader(string(body)))
		r.Host = "unsub.localhost"
		r.Header.Set("Stripe-Signature", signature)
		w := httptest.NewRecorder()
		edge.ServeHTTP(w, r)
		return w
	}
	body, err := json.Marshal(billingmemory.WebhookBody{ID: "evt_1", Type: billing.EventPaymentFailed, Customer: customer})
	require.NoError(t, err)

	assert.Equal(t, http.StatusBadRequest, post(body, billing.SignHMAC([]byte("another secret"), body)).Code, "a forged webhook is refused")
	result, err := core.BillingAccount.CheckGrace(t.Context())
	require.NoError(t, err)
	assert.Zero(t, result.InGrace, "a refused webhook changed nothing")

	assert.Equal(t, http.StatusOK, post(body, billing.SignHMAC([]byte(testWebhookSecret), body)).Code)
	assert.Equal(t, http.StatusOK, post(body, billing.SignHMAC([]byte(testWebhookSecret), body)).Code, "the provider's retry is acknowledged")
	result, err = core.BillingAccount.CheckGrace(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, result.InGrace, "the failed payment started one grace period")
}

func TestBillingPagesAreOffWithoutAReturnURL(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.BillingDriver = app.BillingDriverMemory
	core, _ := wired(t, cfg)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)

	_, err := corev1connect.NewBillingServiceClient(srv.Client(), srv.URL).CreatePortalSession(t.Context(), bearer(&corev1.CreatePortalSessionRequest{}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed_precondition", "the refusal is BILLING_NOT_ENABLED")
}
