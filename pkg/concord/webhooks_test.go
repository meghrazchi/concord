package concord

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/pkg/webhook"
)

var hookTime = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func TestVerifyWebhook(t *testing.T) {
	t.Parallel()
	secret := []byte("whsec_abc")
	body := []byte(`{"id":"evt_1","type":"email.delivered"}`)
	header := webhook.Sign(secret, body, hookTime)
	require.NoError(t, VerifyWebhook(secret, header, body, hookTime.Add(time.Minute), 0))
	for name, tc := range map[string]struct {
		secret []byte
		header string
		body   []byte
		now    time.Time
		want   error
	}{
		"no secret":    {nil, header, body, hookTime, ErrWebhookNoSecret},
		"no header":    {secret, "", body, hookTime, ErrWebhookMissingHeader},
		"malformed":    {secret, "t=x", body, hookTime, ErrWebhookMalformedHeader},
		"expired":      {secret, header, body, hookTime.Add(6 * time.Minute), ErrWebhookTimestampExpired},
		"future":       {secret, header, body, hookTime.Add(-6 * time.Minute), ErrWebhookTimestampFuture},
		"tampered":     {secret, header, []byte(`{"id":"evt_2"}`), hookTime, ErrWebhookSignature},
		"wrong secret": {[]byte("whsec_other"), header, body, hookTime, ErrWebhookSignature},
	} {
		require.ErrorIs(t, VerifyWebhook(tc.secret, tc.header, tc.body, tc.now, 5*time.Minute), tc.want, name)
	}
	require.NoError(t, VerifyWebhook(secret, header, body, hookTime.Add(time.Hour), 2*time.Hour), "a custom tolerance")
}

func FuzzVerifyWebhook(f *testing.F) {
	secret := []byte("whsec_fuzz")
	body := []byte(`{"a":1}`)
	f.Add(webhook.Sign(secret, body, hookTime), body)
	f.Add("t=1,v1=00", []byte{})
	f.Add("", []byte("x"))
	f.Add("t=99999999999999999999,v1=zz,v1=", []byte("{}"))
	f.Fuzz(func(t *testing.T, header string, b []byte) {
		err := VerifyWebhook(secret, header, b, hookTime, 0)
		if err == nil && !strings.Contains(header, "v1=") {
			t.Fatalf("accepted a header without a signature: %q", header)
		}
		// A body other than the signed one never verifies against the seed.
		if !bytes.Equal(b, body) && VerifyWebhook(secret, webhook.Sign(secret, body, hookTime), b, hookTime, 0) == nil {
			t.Fatalf("a signature verified a different body")
		}
	})
}

func ExampleVerifyWebhook() {
	secret := []byte("whsec_example")
	body := []byte(`{"id":"evt_1","type":"email.delivered"}`)
	header := webhook.Sign(secret, body, hookTime) // what Concord sends
	fmt.Println(VerifyWebhook(secret, header, body, hookTime, 0))
	fmt.Println(VerifyWebhook(secret, header, []byte(`{}`), hookTime, 0))
	// Output:
	// <nil>
	// webhook: signature mismatch
}

func TestWebhookClient(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var seen []string
	now := hookTime
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("Idempotency-Key")+" "+string(b))
		mu.Unlock()
		switch {
		case r.URL.Path == "/v1/webhooks" && r.Method == http.MethodPost:
			writeJSON(w, 201, CreatedWebhook{Endpoint: WebhookEndpoint{ID: "whk_1", Active: true, CreatedAt: &now}, SigningSecret: "whsec_s3cret"})
		case r.URL.Path == "/v1/webhooks" && r.Method == http.MethodGet:
			if r.URL.Query().Get("cursor") == "" {
				writeJSON(w, 200, Page[WebhookEndpoint]{Data: []WebhookEndpoint{{ID: "whk_1"}}, NextCursor: "c2"})
				return
			}
			writeJSON(w, 200, Page[WebhookEndpoint]{Data: []WebhookEndpoint{{ID: "whk_2"}}})
		case r.URL.Path == "/v1/webhooks/whk_1" && r.Method == http.MethodDelete:
			w.WriteHeader(204)
		case r.URL.Path == "/v1/webhooks/whk_1/deliveries":
			writeJSON(w, 200, Page[WebhookDelivery]{Data: []WebhookDelivery{{ID: "whd_1", Status: "dlq", LastHTTPCode: 500}}})
		case r.URL.Path == "/v1/webhooks/deliveries/whd_1/replay":
			writeJSON(w, 202, WebhookDelivery{ID: "whd_2", Status: "pending"})
		default:
			problemJSON(w, 404, "NOT_FOUND", "nope")
		}
	})
	client, _ := newClient(t, mux)
	ctx := t.Context()

	created, err := client.CreateWebhook(ctx, &CreateWebhookRequest{URL: "https://hooks.example.com", Events: []string{"email.delivered"}})
	require.NoError(t, err)
	assert.Equal(t, "whsec_s3cret", created.SigningSecret)
	assert.NotContains(t, fmt.Sprintf("%v %s %#v", *created, *created, *created), "s3cret")
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("created", "hook", *created)
	assert.NotContains(t, buf.String(), "s3cret")
	_, err = client.CreateWebhook(ctx, &CreateWebhookRequest{URL: "https://x"})
	require.Error(t, err)
	_, err = client.CreateWebhook(ctx, nil)
	require.Error(t, err)

	var ids []string
	for e, err := range client.Webhooks(ctx, &ListOptions{Limit: 1}) {
		require.NoError(t, err)
		ids = append(ids, e.ID)
	}
	assert.Equal(t, []string{"whk_1", "whk_2"}, ids)
	for _, err := range client.Webhooks(ctx, nil) {
		require.NoError(t, err)
		break
	}

	require.NoError(t, client.DeleteWebhook(ctx, "whk_1"))
	require.Error(t, client.DeleteWebhook(ctx, ""))
	dels, err := client.ListWebhookDeliveries(ctx, "whk_1", nil)
	require.NoError(t, err)
	assert.Equal(t, "dlq", dels.Data[0].Status)
	_, err = client.ListWebhookDeliveries(ctx, "", nil)
	require.Error(t, err)
	rep, err := client.ReplayWebhookDelivery(ctx, "whd_1", IdempotencyKey("replay-1"))
	require.NoError(t, err)
	assert.Equal(t, "whd_2", rep.ID)
	_, err = client.ReplayWebhookDelivery(ctx, "")
	require.Error(t, err)
	err = client.DeleteWebhook(ctx, "missing")
	require.ErrorIs(t, err, ErrNotFound)

	mu.Lock()
	defer mu.Unlock()
	var body map[string]any
	_, raw, found := strings.Cut(seen[0], " {")
	require.True(t, found)
	require.NoError(t, json.Unmarshal([]byte("{"+raw), &body))
	assert.Equal(t, "https://hooks.example.com", body["url"])
	assert.Contains(t, seen, "POST /v1/webhooks/deliveries/whd_1/replay replay-1 ")
}
