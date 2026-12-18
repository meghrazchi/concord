// Package stripe is the billing driver for Stripe (ADR-027 addendum
// 2026-12-16). It talks to Stripe's REST API over HTTPS with the standard
// library instead of the stripe-go SDK: Concord calls a handful of endpoints, the
// webhook signature check and the event mapping have to be written and
// fuzzed here either way, every request goes through one http.Client with
// a deadline, and a pinned API version plus a small, reviewable surface
// keeps a large generated dependency (and its vulnerability history) out
// of the Mail Core.
//
// What Stripe learns (docs/COMPLIANCE.md section 7): the opaque organization
// ID (customer metadata), the display name and the billing contact. Card and
// bank details are entered on pages Stripe hosts and never reach Concord.
// Nothing the driver logs or returns in an error holds a customer's name or
// email: errors carry Stripe's error type and code, never its message.
package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/billing"
)

// Name is the driver name.
const Name = "stripe"

// Defaults of Config.
const (
	// DefaultBaseURL is Stripe's API.
	DefaultBaseURL = "https://api.stripe.com"
	// DefaultAPIVersion is the Stripe API version every request pins, so a
	// change of Stripe's default never changes the shapes the driver reads.
	DefaultAPIVersion = "2025-03-31.basil"
	// DefaultMeterEventName is the meter that counts recipients accepted.
	DefaultMeterEventName = "concord_recipients_accepted"
	// DefaultTimeout bounds one request to Stripe.
	DefaultTimeout = 20 * time.Second
	// OrgMetadataKey is the customer metadata key that holds the opaque
	// organization ID.
	OrgMetadataKey = "concord_org_id"
	// maxResponseBytes bounds a response read; Stripe's are a few KiB.
	maxResponseBytes = 1 << 20
)

// orgIDPattern is what an organization ID may hold. The ID goes into a
// search query, so anything outside this alphabet is refused instead of
// escaped.
var orgIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Config configures the driver.
type Config struct {
	// APIKey is the secret key (sk_... or a restricted rk_... key with the
	// permissions the driver needs). Required; never logged.
	APIKey string
	// WebhookSecrets are the signing secrets of the webhook endpoint (whsec_...).
	// Several are accepted while one is being rotated; empty means the
	// driver has no webhooks.
	WebhookSecrets []string
	// PlanForProduct maps a Stripe product ID to a plan name; nil maps none.
	// A product, not a price, names the plan: prices are replaced when an
	// amount changes, and subscriptions keep the archived one.
	PlanForProduct func(productID string) (plan string, ok bool)
	// PriceCacheTTL is how long a lookup key resolves to a cached price ID;
	// zero means DefaultPriceCacheTTL.
	PriceCacheTTL time.Duration
	// BaseURL is Stripe's API root; empty means DefaultBaseURL (tests point
	// it at a fake).
	BaseURL string
	// APIVersion is the pinned Stripe-Version; empty means DefaultAPIVersion.
	APIVersion string
	// MeterEventName is the name of the meter; empty means
	// DefaultMeterEventName.
	MeterEventName string
	// BankTransferType is the Stripe bank transfer type offered when the
	// bank_transfer method is passed explicitly (for example
	// eu_bank_transfer); empty means eu_bank_transfer.
	BankTransferType string
	// HTTPClient sends the requests; nil uses a client with DefaultTimeout.
	HTTPClient *http.Client
	// Now is the clock of the signature tolerance; nil uses time.Now.
	Now func() time.Time
}

// Provider is the Stripe driver.
type Provider struct {
	cfg    Config
	client *http.Client

	priceMu    sync.Mutex
	priceCache map[string]cachedPrice
}

var (
	_ billing.Provider    = (*Provider)(nil)
	_ billing.HostedPages = (*Provider)(nil)
)

// New returns a driver. Errors: an empty API key, or a BaseURL that is not
// an absolute http(s) URL.
func New(cfg Config) (*Provider, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("stripe: an API key is required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	if base, err := url.Parse(cfg.BaseURL); err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" {
		return nil, errors.New("stripe: BaseURL must be an absolute http(s) URL")
	}
	cfg.BaseURL = strings.TrimSuffix(cfg.BaseURL, "/")
	if cfg.APIVersion == "" {
		cfg.APIVersion = DefaultAPIVersion
	}
	if cfg.MeterEventName == "" {
		cfg.MeterEventName = DefaultMeterEventName
	}
	if cfg.BankTransferType == "" {
		cfg.BankTransferType = "eu_bank_transfer"
	}
	if cfg.PriceCacheTTL <= 0 {
		cfg.PriceCacheTTL = DefaultPriceCacheTTL
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: DefaultTimeout}
	}
	return &Provider{cfg: cfg, client: client, priceCache: map[string]cachedPrice{}}, nil
}

// Name implements billing.Provider.
func (*Provider) Name() string { return Name }

// APIError is a refusal by Stripe. It holds Stripe's error type and code and
// never its message, which can quote customer data.
type APIError struct {
	// Status is the HTTP status.
	Status int
	// Type is Stripe's error type (invalid_request_error, ...).
	Type string
	// Code is Stripe's error code, when it gives one.
	Code string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("stripe: request refused: status %d, type %q, code %q", e.Status, e.Type, e.Code)
}

// Is makes a rate limit or a server failure match billing.ErrTemporary.
func (e *APIError) Is(target error) bool {
	return target == billing.ErrTemporary && (e.Status == http.StatusTooManyRequests || e.Status >= http.StatusInternalServerError)
}

// call sends one form-encoded request and decodes the JSON answer into out
// (nil discards it). idempotencyKey, when set, is Stripe's Idempotency-Key.
func (p *Provider) call(ctx context.Context, method, path string, form url.Values, idempotencyKey string, out any) error {
	target := p.cfg.BaseURL + path
	var body io.Reader
	if method == http.MethodGet {
		if len(form) > 0 {
			target += "?" + form.Encode()
		}
	} else {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return fmt.Errorf("stripe: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	req.Header.Set("Stripe-Version", p.cfg.APIVersion)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	res, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("stripe: %s %s: %w: %w", method, path, billing.ErrTemporary, err)
	}
	defer func() {
		// Draining keeps the connection reusable; a failure changes nothing.
		if _, err := io.Copy(io.Discard, io.LimitReader(res.Body, maxResponseBytes)); err != nil {
			return // the connection is not reused; nothing else to do
		}
		if err := res.Body.Close(); err != nil {
			return // closing a drained body cannot fail in a way that matters
		}
	}()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("stripe: %s %s: read response: %w: %w", method, path, billing.ErrTemporary, err)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return decodeAPIError(res.StatusCode, raw)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("stripe: %s %s: decode response: %w", method, path, err)
	}
	return nil
}

func decodeAPIError(status int, raw []byte) error {
	var envelope struct {
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return &APIError{Status: status} // an unreadable body leaves the type and code empty
	}
	return &APIError{Status: status, Type: envelope.Error.Type, Code: envelope.Error.Code}
}

// customerObject is the part of a Stripe customer the driver reads.
type customerObject struct {
	ID string `json:"id"`
}

// SyncCustomer implements billing.Provider. It updates the customer the
// caller already holds, or finds the customer carrying the organization's
// metadata, or creates one; the create carries an idempotency key, so two
// replicas syncing a new organization at once create one customer.
func (p *Provider) SyncCustomer(ctx context.Context, customer billing.Customer) (string, error) {
	if !orgIDPattern.MatchString(customer.OrgID) {
		return "", errors.New("stripe: the organization ID is not a valid reference")
	}
	form := url.Values{}
	form.Set("name", customer.DisplayName)
	form.Set("metadata["+OrgMetadataKey+"]", customer.OrgID)
	if customer.BillingContact != "" {
		form.Set("email", customer.BillingContact)
	}
	ref := customer.ExistingRef
	if ref == "" {
		found, err := p.findCustomer(ctx, customer.OrgID)
		if err != nil {
			return "", err
		}
		ref = found
	}
	var out customerObject
	if ref != "" {
		if err := p.call(ctx, http.MethodPost, "/v1/customers/"+url.PathEscape(ref), form, "", &out); err != nil {
			return "", err
		}
	} else if err := p.call(ctx, http.MethodPost, "/v1/customers", form, "concord-customer-"+customer.OrgID, &out); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", errors.New("stripe: the customer answer has no ID")
	}
	return out.ID, nil
}

// findCustomer returns the customer whose metadata names orgID, or "".
func (p *Provider) findCustomer(ctx context.Context, orgID string) (string, error) {
	query := url.Values{}
	query.Set("query", "metadata['"+OrgMetadataKey+"']:'"+orgID+"'")
	query.Set("limit", "1")
	var out struct {
		Data []customerObject `json:"data"`
	}
	if err := p.call(ctx, http.MethodGet, "/v1/customers/search", query, "", &out); err != nil {
		return "", err
	}
	if len(out.Data) == 0 {
		return "", nil
	}
	return out.Data[0].ID, nil
}

// ReportUsage implements billing.Provider: one meter event per record. The
// export ledger's key is both the event identifier and Stripe's
// Idempotency-Key, so a retry never bills twice.
func (p *Provider) ReportUsage(ctx context.Context, record billing.UsageRecord) error {
	if err := record.Validate(); err != nil {
		return err //nolint:wrapcheck // already names the field
	}
	if record.Metric != billing.MetricRecipientsAccepted {
		return fmt.Errorf("stripe: metric %q has no meter", record.Metric)
	}
	form := url.Values{}
	form.Set("event_name", p.cfg.MeterEventName)
	form.Set("identifier", record.IdempotencyKey)
	form.Set("payload[stripe_customer_id]", record.CustomerRef)
	form.Set("payload[value]", strconv.FormatInt(record.Quantity, 10))
	// The end of the usage day: a closed day, so never in the future.
	form.Set("timestamp", strconv.FormatInt(record.Day.UTC().Truncate(24*time.Hour).Add(24*time.Hour-time.Second).Unix(), 10))
	return p.call(ctx, http.MethodPost, "/v1/billing/meter_events", form, record.IdempotencyKey, nil)
}
