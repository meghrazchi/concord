package concord

import (
	"context"
	"errors"
	"iter"
	"log/slog"
	"net/http"
	"time"

	"github.com/meghrazchi/concord/pkg/webhook"
)

// Webhook verification headers and failures, re-exported from pkg/webhook so
// receivers need only this package.
const (
	// WebhookSignatureHeader carries t=<unix>,v1=<hex HMAC-SHA256>.
	WebhookSignatureHeader = webhook.SignatureHeader
	// WebhookEventIDHeader carries the event ID; use it to de-duplicate.
	WebhookEventIDHeader = webhook.EventIDHeader
)

// Typed VerifyWebhook failures. Compare with errors.Is.
var (
	ErrWebhookNoSecret         = webhook.ErrNoSecret
	ErrWebhookMissingHeader    = webhook.ErrMissingHeader
	ErrWebhookMalformedHeader  = webhook.ErrMalformedHeader
	ErrWebhookTimestampExpired = webhook.ErrTimestampExpired
	ErrWebhookTimestampFuture  = webhook.ErrTimestampFuture
	ErrWebhookSignature        = webhook.ErrSignatureMismatch
)

// VerifyWebhook reports whether a delivery is authentic: header is the
// X-Concord-Signature value, body the raw request body (before any JSON
// decoding), secret the endpoint's signing secret ("whsec_..." as returned
// by CreateWebhook, used verbatim as the HMAC key), now the receiver's
// clock, and tolerance the accepted clock distance (five minutes when <= 0).
// It compares in constant time and returns nil or one of the ErrWebhook*
// errors.
//
//	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
//	if err := concord.VerifyWebhook(secret, r.Header.Get(concord.WebhookSignatureHeader), body, time.Now(), 0); err != nil {
//		http.Error(w, "bad signature", http.StatusBadRequest)
//		return
//	}
func VerifyWebhook(secret []byte, header string, body []byte, now time.Time, tolerance time.Duration) error {
	return webhook.Verify(secret, header, body, now, tolerance) //nolint:wrapcheck // the typed errors are the API
}

// WebhookEndpoint is a registered webhook receiver. Its signing secret is
// never part of it.
type WebhookEndpoint struct {
	ID             string     `json:"id"`
	URL            string     `json:"url"`
	Events         []string   `json:"events"`
	Active         bool       `json:"active"`
	DisabledReason string     `json:"disabled_reason,omitempty"`
	CreatedAt      *time.Time `json:"created_at,omitempty"`
	FailingSince   *time.Time `json:"failing_since,omitempty"`
}

// CreateWebhookRequest is the body of POST /v1/webhooks.
type CreateWebhookRequest struct {
	// URL is the https receiver on a public address.
	URL string `json:"url"`
	// Events are the event types to receive, for example "email.delivered".
	Events []string `json:"events"`
}

// CreatedWebhook is returned once when an endpoint is created.
type CreatedWebhook struct {
	Endpoint WebhookEndpoint `json:"endpoint"`
	// SigningSecret verifies deliveries (VerifyWebhook). It is shown only
	// now; store it securely.
	SigningSecret string `json:"signing_secret"`
}

// String redacts the signing secret.
func (c CreatedWebhook) String() string {
	return "CreatedWebhook{id: " + c.Endpoint.ID + ", signing_secret: [REDACTED]}"
}

// GoString redacts the signing secret in %#v output.
func (c CreatedWebhook) GoString() string { return c.String() }

// LogValue redacts the signing secret when the value is logged with log/slog.
func (c CreatedWebhook) LogValue() slog.Value {
	return slog.GroupValue(slog.String("id", c.Endpoint.ID), slog.String("signing_secret", "[REDACTED]"))
}

// WebhookDelivery is one attempt series of one event to one endpoint.
type WebhookDelivery struct {
	ID           string     `json:"id"`
	EndpointID   string     `json:"endpoint_id"`
	EventID      string     `json:"event_id"`
	EventType    string     `json:"event_type"`
	Status       string     `json:"status"` // pending, delivered, retrying, dlq
	Attempts     int        `json:"attempts"`
	LastHTTPCode int        `json:"last_http_code,omitempty"`
	NextRetryAt  *time.Time `json:"next_retry_at,omitempty"`
	CreatedAt    *time.Time `json:"created_at,omitempty"`
}

// CreateWebhook registers an endpoint (POST /v1/webhooks). The returned
// signing secret is shown only once.
func (c *Client) CreateWebhook(ctx context.Context, req *CreateWebhookRequest, opts ...CallOption) (*CreatedWebhook, error) {
	if req == nil || req.URL == "" || len(req.Events) == 0 {
		return nil, errors.New("concord: webhook url and events are required")
	}
	var out CreatedWebhook
	if err := c.do(ctx, http.MethodPost, "/v1/webhooks", nil, req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListWebhooks returns one page of endpoints, newest first.
func (c *Client) ListWebhooks(ctx context.Context, o *ListOptions) (*Page[WebhookEndpoint], error) {
	return getPage[WebhookEndpoint](ctx, c, "/v1/webhooks", o.values())
}

// Webhooks iterates over all endpoints.
func (c *Client) Webhooks(ctx context.Context, o *ListOptions) iter.Seq2[WebhookEndpoint, error] {
	var base ListOptions
	if o != nil {
		base = *o
	}
	return paginate(&base, func(lo *ListOptions) (*Page[WebhookEndpoint], error) { return c.ListWebhooks(ctx, lo) })
}

// DeleteWebhook deletes an endpoint and its deliveries (DELETE /v1/webhooks/{id}).
func (c *Client) DeleteWebhook(ctx context.Context, id string) error {
	if err := requireID("webhook id", id); err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, "/v1/webhooks/"+esc(id), nil, nil, nil, nil)
}

// ListWebhookDeliveries returns one page of an endpoint's deliveries.
func (c *Client) ListWebhookDeliveries(ctx context.Context, endpointID string, o *ListOptions) (*Page[WebhookDelivery], error) {
	if err := requireID("webhook id", endpointID); err != nil {
		return nil, err
	}
	return getPage[WebhookDelivery](ctx, c, "/v1/webhooks/"+esc(endpointID)+"/deliveries", o.values())
}

// ReplayWebhookDelivery sends a delivery's event again as a new delivery
// (POST /v1/webhooks/deliveries/{id}/replay).
func (c *Client) ReplayWebhookDelivery(ctx context.Context, deliveryID string, opts ...CallOption) (*WebhookDelivery, error) {
	if err := requireID("delivery id", deliveryID); err != nil {
		return nil, err
	}
	var out WebhookDelivery
	if err := c.do(ctx, http.MethodPost, "/v1/webhooks/deliveries/"+esc(deliveryID)+"/replay", nil, nil, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}
