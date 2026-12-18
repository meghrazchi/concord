package stripe

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/billing"
)

// SignatureHeader is the header Stripe signs a webhook in.
const SignatureHeader = "Stripe-Signature"

// SignatureTolerance is how far the signed timestamp may be from the
// receiver's clock. It bounds replay of a captured request; the core's
// event-ID store stops the replay inside the window.
const SignatureTolerance = 5 * time.Minute

// Limits of a signature header, so a hostile header costs bounded work.
const (
	maxSignatureHeaderBytes = 2048
	maxSignatureCandidates  = 16
)

// errMalformedHeader is every reason a Stripe-Signature header cannot be
// read.
var errMalformedHeader = errors.New("stripe: malformed signature header")

// Signature is a parsed Stripe-Signature header: the signed timestamp and
// every v1 signature (hex). Stripe sends several v1 values while a webhook
// secret is being rolled, one per active secret.
type Signature struct {
	// Timestamp is the signed time, Unix seconds.
	Timestamp int64
	// V1 are the HMAC-SHA256 signatures, decoded.
	V1 [][]byte
}

// ParseSignatureHeader reads "t=<unix>,v1=<hex>,v1=<hex>,v0=<hex>". Other
// schemes (v0 is Stripe's test scheme) and unknown keys are skipped. It
// refuses a header with no timestamp or no usable v1 value, an oversize
// header and one with more than maxSignatureCandidates values.
func ParseSignatureHeader(header string) (Signature, error) {
	if header == "" || len(header) > maxSignatureHeaderBytes {
		return Signature{}, errMalformedHeader
	}
	var parsed Signature
	haveTimestamp := false
	items := strings.Split(header, ",")
	if len(items) > maxSignatureCandidates {
		return Signature{}, errMalformedHeader
	}
	for _, item := range items {
		key, value, found := strings.Cut(strings.TrimSpace(item), "=")
		if !found {
			continue
		}
		switch key {
		case "t":
			seconds, err := strconv.ParseInt(value, 10, 64)
			if err != nil || seconds <= 0 || haveTimestamp {
				return Signature{}, errMalformedHeader
			}
			parsed.Timestamp, haveTimestamp = seconds, true
		case "v1":
			decoded, err := hex.DecodeString(value)
			if err != nil || len(decoded) != sha256.Size {
				continue // a signature this driver cannot compare is not a match
			}
			parsed.V1 = append(parsed.V1, decoded)
		}
	}
	if !haveTimestamp || len(parsed.V1) == 0 {
		return Signature{}, errMalformedHeader
	}
	return parsed, nil
}

// SignPayload is the signature Stripe computes: the hex HMAC-SHA256 of
// "<timestamp>.<raw body>" under the secret. It is exported for the fake
// Stripe server of tests.
func SignPayload(secret string, timestamp int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// verify checks the header against every configured secret, accepting a
// match of any v1 value with any secret, so a rotation has no gap in which
// valid requests are refused.
func (p *Provider) verify(header http.Header, body []byte) error {
	if len(p.cfg.WebhookSecrets) == 0 {
		return billing.ErrUnsupported
	}
	signature, err := ParseSignatureHeader(header.Get(SignatureHeader))
	if err != nil {
		return fmt.Errorf("%w: %w", billing.ErrInvalidSignature, err)
	}
	age := p.cfg.Now().Sub(time.Unix(signature.Timestamp, 0))
	if age > SignatureTolerance || age < -SignatureTolerance {
		return fmt.Errorf("%w: the timestamp is outside the %s tolerance", billing.ErrInvalidSignature, SignatureTolerance)
	}
	matched := false
	for _, secret := range p.cfg.WebhookSecrets {
		want, decodeErr := hex.DecodeString(SignPayload(secret, signature.Timestamp, body))
		if decodeErr != nil {
			continue
		}
		for _, got := range signature.V1 {
			// Every pair is compared, so the time taken does not tell which
			// secret or which value matched.
			if hmac.Equal(want, got) {
				matched = true
			}
		}
	}
	if !matched {
		return billing.ErrInvalidSignature
	}
	return nil
}

// event is the part of a Stripe event the driver reads.
type event struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Data struct {
		Object json.RawMessage `json:"object"`
	} `json:"data"`
}

// eventObject is the part of the event's object the mapping reads; one
// struct serves subscriptions, invoices and payment intents.
type eventObject struct {
	ID               string            `json:"id"`
	Amount           int64             `json:"amount"`
	AmountReceived   int64             `json:"amount_received"`
	Currency         string            `json:"currency"`
	Refunded         bool              `json:"refunded"`
	PaymentIntent    string            `json:"payment_intent"`
	Metadata         map[string]string `json:"metadata"`
	Customer         json.RawMessage   `json:"customer"`
	Status           string            `json:"status"`
	CollectionMethod string            `json:"collection_method"`
	DueDate          int64             `json:"due_date"`
	Items            struct {
		Data []struct {
			Price struct {
				Product string `json:"product"`
			} `json:"price"`
		} `json:"data"`
	} `json:"items"`
}

// customerID reads a customer that is an ID or an expanded object.
func (o eventObject) customerID() string {
	var id string
	if json.Unmarshal(o.Customer, &id) == nil {
		return id
	}
	var expanded struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(o.Customer, &expanded) == nil {
		return expanded.ID
	}
	return ""
}

// HandleWebhook implements billing.Provider: it verifies the signature
// and maps the event. Replay protection is the core's (it remembers event
// IDs), because the driver holds no state.
func (p *Provider) HandleWebhook(ctx context.Context, header http.Header, body []byte) (billing.Event, error) {
	if err := p.verify(header, body); err != nil {
		return billing.Event{}, err
	}
	var parsed event
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.ID == "" || parsed.Type == "" {
		return billing.Event{}, fmt.Errorf("stripe: malformed event: %w", billing.ErrInvalidSignature)
	}
	var object eventObject
	if len(parsed.Data.Object) > 0 {
		if err := json.Unmarshal(parsed.Data.Object, &object); err != nil {
			return billing.Event{}, fmt.Errorf("stripe: malformed event object: %w", billing.ErrInvalidSignature)
		}
	}
	result := billing.Event{ID: parsed.ID, Type: billing.EventIgnored, CustomerRef: object.customerID()}
	if err := p.mapEvent(ctx, &result, parsed.Type, object); err != nil {
		return billing.Event{}, err
	}
	return result, nil
}

// mapEvent sets result's type and details from a Stripe event type and its
// object; an event type the core does not act on stays ignored.
func (p *Provider) mapEvent(ctx context.Context, result *billing.Event, eventType string, object eventObject) error {
	switch eventType {
	case "customer.subscription.created", "customer.subscription.updated":
		p.mapSubscription(result, object)
	case "customer.subscription.deleted":
		result.Type = billing.EventPlanEnded
	case "invoice.payment_failed", "payment_intent.payment_failed":
		result.Type = billing.EventPaymentFailed
		if object.CollectionMethod == "send_invoice" && object.DueDate > 0 {
			result.DueAt = time.Unix(object.DueDate, 0).UTC()
		}
	case "invoice.paid":
		result.Type = billing.EventPaymentRecovered
	case "payment_intent.succeeded":
		mapPaymentSucceeded(result, object)
	case "payment_intent.processing":
		result.Type = billing.EventPaymentPending
		if isCreditPurchase(object) {
			result.Type = billing.EventIgnored // credits wait for the payment to succeed
		}
	case "charge.refunded", "charge.dispute.created":
		return p.mapCreditReversal(ctx, result, eventType, object)
	}
	return nil
}

// isCreditPurchase tells a credit purchase's payment intent from any other.
func isCreditPurchase(object eventObject) bool {
	return object.Metadata[billing.CreditPurposeKey] == billing.CreditPurposeValue
}

// mapPaymentSucceeded maps a succeeded payment intent: a credit purchase
// adds credits, any other payment is a recovered subscription payment.
func mapPaymentSucceeded(result *billing.Event, object eventObject) {
	if !isCreditPurchase(object) {
		result.Type = billing.EventPaymentRecovered
		return
	}
	result.Type = billing.EventCreditPurchased
	result.PaymentID = object.ID
	result.Amount = object.AmountReceived
	if result.Amount == 0 {
		result.Amount = object.Amount
	}
	result.Currency = strings.ToLower(object.Currency)
}

// mapCreditReversal maps a refund or a dispute of a credit purchase. Neither
// event carries the payment's metadata or, for a dispute, its customer, so
// the driver reads the payment intent. A partial refund and a payment that
// bought no credits change nothing: staff reverse a partial refund by hand.
func (p *Provider) mapCreditReversal(ctx context.Context, result *billing.Event, eventType string, object eventObject) error {
	if object.PaymentIntent == "" || (eventType == "charge.refunded" && !object.Refunded) {
		return nil
	}
	paymentID := object.PaymentIntent
	var intent eventObject
	if err := p.call(ctx, http.MethodGet, "/v1/payment_intents/"+url.PathEscape(paymentID), nil, "", &intent); err != nil {
		return err
	}
	if !isCreditPurchase(intent) {
		return nil
	}
	result.Type = billing.EventCreditPurchaseReversed
	result.PaymentID = paymentID
	result.CustomerRef = intent.customerID()
	return nil
}

// mapSubscription maps a subscription's status and price to a plan event.
// A subscription that has not started (incomplete) or is paused changes
// nothing; one that ended is the end of the plan; a live one is a plan
// change to the plan its price names (empty when no price is Concord's).
func (p *Provider) mapSubscription(result *billing.Event, object eventObject) {
	switch object.Status {
	case "canceled", "incomplete_expired":
		result.Type = billing.EventPlanEnded
	case "active", "trialing", "past_due", "unpaid":
		result.Type = billing.EventPlanChanged
		if p.cfg.PlanForProduct == nil {
			return
		}
		for _, item := range object.Items.Data {
			if name, ok := p.cfg.PlanForProduct(item.Price.Product); ok {
				result.Plan = name
				return
			}
		}
	}
}
