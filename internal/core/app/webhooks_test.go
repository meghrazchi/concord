package app_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/logging"
	sig "github.com/meghrazchi/concord/pkg/webhook"
)

type received struct {
	header, event string
	body          []byte
}

// TestWireDeliversWebhooks registers an endpoint over ConnectRPC, sends a
// message and receives the signed email.queued delivery: the fan-out,
// dispatcher and poster are wired end to end.
func TestWireDeliversWebhooks(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var got []received
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, received{r.Header.Get(sig.SignatureHeader), r.Header.Get("X-Concord-Event-Type"), b})
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(hook.Close)

	cfg := memoryConfig()
	cfg.WebhookAllowInsecure = true
	core, _ := wired(t, cfg)
	require.NotNil(t, core.Webhooks)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)

	hooks := corev1connect.NewWebhookServiceClient(srv.Client(), srv.URL)
	created, err := hooks.CreateWebhookEndpoint(t.Context(), bearer(&corev1.CreateWebhookEndpointRequest{
		Url: hook.URL + "/concord", Events: []string{"email.queued"}, IdempotencyKey: "hook-1",
	}))
	require.NoError(t, err)
	secret := []byte(created.Msg.GetSigningSecret())

	stop := core.Start(t.Context(), logging.New(io.Discard, logging.Options{}))
	t.Cleanup(func() { require.NoError(t, stop(t.Context())) })
	msgs := corev1connect.NewMessageServiceClient(srv.Client(), srv.URL)
	_, err = msgs.SendMessage(t.Context(), bearer(&corev1.SendMessageRequest{
		From: "App <app@acme.test>", To: []string{"user@example.org"},
		Subject: "Hello", Text: "Hi there", IdempotencyKey: "hook-msg-1",
	}))
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 1
	}, 10*time.Second, 20*time.Millisecond)
	mu.Lock()
	r := got[0]
	mu.Unlock()
	assert.Equal(t, "email.queued", r.event)
	require.NoError(t, sig.Verify(secret, r.header, r.body, time.Now(), 5*time.Minute))

	dels, err := hooks.ListWebhookDeliveries(t.Context(), bearer(&corev1.ListWebhookDeliveriesRequest{EndpointId: created.Msg.GetEndpoint().GetId()}))
	require.NoError(t, err)
	require.Len(t, dels.Msg.GetDeliveries(), 1)
	assert.Eventually(t, func() bool {
		dels, err := hooks.ListWebhookDeliveries(t.Context(), bearer(&corev1.ListWebhookDeliveriesRequest{EndpointId: created.Msg.GetEndpoint().GetId()}))
		return err == nil && dels.Msg.GetDeliveries()[0].GetStatus() == corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_DELIVERED
	}, 5*time.Second, 20*time.Millisecond)
}

// TestWireWebhooksNeedKeys leaves WebhookService unmounted without a
// KeyManager (signing secrets are sealed).
func TestWireWebhooksNeedKeys(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.KeysDriver = ""
	d, err := app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	core, err := app.Wire(cfg, d, logging.New(io.Discard, logging.Options{}))
	require.NoError(t, err)
	assert.Nil(t, core.Webhooks)
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	_, err = corev1connect.NewWebhookServiceClient(srv.Client(), srv.URL).ListWebhookEndpoints(t.Context(), bearer(&corev1.ListWebhookEndpointsRequest{}))
	require.Error(t, err)
}
