package model

import (
	"fmt"
	"slices"
	"time"
)

// WebhookEventType is a customer-visible event name (docs/API.md §5).
type WebhookEventType string

// Documented webhook event types. Endpoints may subscribe to any of them,
// including those the core does not emit yet.
const (
	WebhookEmailQueued       WebhookEventType = "email.queued"
	WebhookEmailSent         WebhookEventType = "email.sent"
	WebhookEmailDelivered    WebhookEventType = "email.delivered"
	WebhookEmailDeferred     WebhookEventType = "email.deferred"
	WebhookEmailBounced      WebhookEventType = "email.bounced"
	WebhookEmailComplained   WebhookEventType = "email.complained"
	WebhookEmailUnsubscribed WebhookEventType = "email.unsubscribed"
	WebhookEmailOpened       WebhookEventType = "email.opened"
	WebhookEmailClicked      WebhookEventType = "email.clicked"
	WebhookEmailInbound      WebhookEventType = "email.inbound_parsed"
	WebhookDomainVerified    WebhookEventType = "domain.verified"
	WebhookDomainDegraded    WebhookEventType = "domain.dns_degraded"
	WebhookDomainReleased    WebhookEventType = "domain.released"
	WebhookDomainTakenOver   WebhookEventType = "domain.taken_over"
	WebhookDomainOwnerLost   WebhookEventType = "domain.ownership_lost"
	WebhookSendingPaused     WebhookEventType = "sending.paused"
	WebhookSendingResumed    WebhookEventType = "sending.resumed"
	WebhookPlanChanged       WebhookEventType = "plan.changed"
)

var webhookEventTypes = []WebhookEventType{
	WebhookEmailQueued, WebhookEmailSent, WebhookEmailDelivered, WebhookEmailDeferred, WebhookEmailBounced,
	WebhookEmailComplained, WebhookEmailUnsubscribed, WebhookEmailOpened, WebhookEmailClicked, WebhookEmailInbound,
	WebhookDomainVerified, WebhookDomainDegraded, WebhookDomainReleased, WebhookDomainTakenOver, WebhookDomainOwnerLost,
	WebhookSendingPaused, WebhookSendingResumed, WebhookPlanChanged,
}

// WebhookEventTypes returns every documented event type (a copy).
func WebhookEventTypes() []WebhookEventType { return slices.Clone(webhookEventTypes) }

// Valid reports whether t is a documented event type.
func (t WebhookEventType) Valid() bool { return slices.Contains(webhookEventTypes, t) }

// WebhookEventFor returns the webhook event type of a message event, and
// false for events that have no documented webhook (rejected, suppressed).
func WebhookEventFor(t EventType) (WebhookEventType, bool) {
	switch t {
	case EventQueued:
		return WebhookEmailQueued, true
	case EventSent:
		return WebhookEmailSent, true
	case EventDelivered:
		return WebhookEmailDelivered, true
	case EventDeferred:
		return WebhookEmailDeferred, true
	case EventBounced:
		return WebhookEmailBounced, true
	case EventComplained:
		return WebhookEmailComplained, true
	case EventUnsubscribed:
		return WebhookEmailUnsubscribed, true
	case EventOpened:
		return WebhookEmailOpened, true
	case EventClicked:
		return WebhookEmailClicked, true
	default:
		return "", false
	}
}

// WebhookEndpoint is a customer URL that receives signed event deliveries
// (PLAN.md §3 webhook_endpoints).
type WebhookEndpoint struct {
	// ID is the endpoint ID.
	ID WebhookEndpointID
	// OrgID is the owning organization.
	OrgID OrgID
	// URL is the HTTPS URL deliveries are posted to.
	URL string
	// Events are the subscribed event types (at least one, no duplicates).
	Events []WebhookEventType
	// SecretSealed is the signing secret, envelope-encrypted by the
	// ports.KeyManager with the endpoint's associated data.
	SecretSealed []byte
	// Active is false once the endpoint was disabled.
	Active bool
	// DisabledReason explains why the endpoint was disabled.
	DisabledReason string
	// FailingSince is the start of the current run of failed deliveries
	// (zero while healthy).
	FailingSince time.Time
	// CreatedAt is the creation time.
	CreatedAt time.Time
}

// Subscribed reports whether the endpoint receives events of type t.
func (e *WebhookEndpoint) Subscribed(t WebhookEventType) bool { return slices.Contains(e.Events, t) }

// WebhookDeliveryStatus is the state of one delivery.
type WebhookDeliveryStatus string

// Delivery states (PLAN.md §3 webhook_deliveries.status).
const (
	WebhookPending   WebhookDeliveryStatus = "pending"
	WebhookDelivered WebhookDeliveryStatus = "delivered"
	WebhookRetrying  WebhookDeliveryStatus = "retrying"
	WebhookDLQ       WebhookDeliveryStatus = "dlq"
)

// Valid reports whether s is a known status.
func (s WebhookDeliveryStatus) Valid() bool {
	switch s {
	case WebhookPending, WebhookDelivered, WebhookRetrying, WebhookDLQ:
		return true
	default:
		return false
	}
}

// Due reports whether a delivery in state s still waits for an attempt.
func (s WebhookDeliveryStatus) Due() bool { return s == WebhookPending || s == WebhookRetrying }

// WebhookDelivery is one event queued for one endpoint (transactional
// outbox: it is written in the same transaction as the event).
type WebhookDelivery struct {
	// ID is the delivery ID.
	ID WebhookDeliveryID
	// OrgID is the owning organization.
	OrgID OrgID
	// EndpointID is the target endpoint.
	EndpointID WebhookEndpointID
	// EventID is sent as X-Concord-Event-Id; replays keep it.
	EventID EventID
	// EventType is the event type.
	EventType WebhookEventType
	// Payload is the JSON body. Stores may normalize its formatting (JSONB);
	// the dispatcher signs exactly the bytes it sends.
	Payload []byte
	// Status is the current state.
	Status WebhookDeliveryStatus
	// Attempts counts the claims (attempts started).
	Attempts int
	// LastHTTPCode is the HTTP status of the last attempt (0 if none).
	LastHTTPCode int
	// NextRetryAt is when the delivery is due (pending, retrying) or the
	// end of the current claim; zero once delivered or dead-lettered.
	NextRetryAt time.Time
	// CreatedAt is the enqueue time; the retry window starts here.
	CreatedAt time.Time
}

// WebhookResult is the outcome of one delivery attempt.
type WebhookResult struct {
	// Status is the new state: delivered, retrying or dlq.
	Status WebhookDeliveryStatus
	// HTTPCode is the response status (0 when none was received).
	HTTPCode int
	// NextRetryAt is the next attempt for retrying, zero otherwise.
	NextRetryAt time.Time
	// Attempt is the Attempts value of the claim this result is for (1 or
	// more). It fences the completion: a dispatcher whose lease expired
	// and whose delivery was claimed again cannot overwrite the newer
	// claim's result.
	Attempt int
}

// OrgEvent is a customer-visible event of one organization, before it is
// fanned out to the subscribed endpoints. Message events are converted to
// OrgEvents; other producers (domain status changes, circuit breakers)
// publish them directly.
type OrgEvent struct {
	// ID identifies the event ("evt_...", X-Concord-Event-Id).
	ID EventID
	// Type is the event type.
	Type WebhookEventType
	// OccurredAt is when the event happened.
	OccurredAt time.Time
	// Data is the event's "data" object; it must be JSON-encodable and must
	// not contain secrets.
	Data map[string]any
}

// TooManyWebhookEndpoints is the error of a create beyond the limit of max
// endpoints per organization (ports.MaxWebhookEndpoints).
func TooManyWebhookEndpoints(maxEndpoints int) error {
	return Invalid("url", fmt.Sprintf("the organization already has the maximum of %d endpoints; delete one first", maxEndpoints))
}

// CheckWebhookEndpoint applies the ports.WebhookStore write rules to e for
// orgID: every store driver calls it before CreateWebhookEndpoint.
func CheckWebhookEndpoint(orgID OrgID, endpoint *WebhookEndpoint) error {
	switch {
	case endpoint.ID == "" || endpoint.URL == "" || orgID == "" || endpoint.OrgID != orgID:
		return Invalid("webhook_endpoint", "id and url are required and org_id must match the tenant")
	case len(endpoint.Events) == 0:
		return Invalid("events", "at least one event type is required")
	case len(endpoint.SecretSealed) == 0:
		return Invalid("signing_secret", "the sealed secret is required")
	case endpoint.CreatedAt.IsZero():
		return Invalid("created_at", "must be set")
	}
	for i, t := range endpoint.Events {
		if !t.Valid() || slices.Contains(endpoint.Events[:i], t) {
			return Invalid("events", "unknown or duplicate event type")
		}
	}
	return nil
}

// CheckWebhookDelivery applies the ports.WebhookStore enqueue rules to d for
// orgID. isJSONObject reports whether the payload is one JSON object (the
// caller supplies it so the model stays free of encoding concerns).
func CheckWebhookDelivery(orgID OrgID, d *WebhookDelivery, isJSONObject func([]byte) bool) error {
	switch {
	case d.ID == "" || d.EndpointID == "" || d.EventID == "" || orgID == "" || d.OrgID != orgID:
		return Invalid("webhook_delivery", "id, endpoint_id and event_id are required and org_id must match the tenant")
	case !d.EventType.Valid():
		return Invalid("event_type", "unknown event type")
	case d.Status != WebhookPending:
		return Invalid("status", "new deliveries are pending")
	case !isJSONObject(d.Payload):
		return Invalid("payload", "must be a JSON object")
	case d.CreatedAt.IsZero() || d.NextRetryAt.IsZero():
		return Invalid("created_at", "created_at and next_retry_at must be set")
	}
	return nil
}

// CheckWebhookResult applies the ports.WebhookStore completion rules.
func CheckWebhookResult(r WebhookResult) error {
	if r.Attempt < 1 {
		return Invalid("attempt", "the claimed attempt is required")
	}
	switch r.Status {
	case WebhookDelivered, WebhookDLQ:
		return nil
	case WebhookRetrying:
		if r.NextRetryAt.IsZero() {
			return Invalid("next_retry_at", "is required when retrying")
		}
		return nil
	default:
		return Invalid("status", "must be delivered, retrying or dlq")
	}
}
