package httpapi

import (
	"net/http"
	"slices"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

const (
	maxWebhookURLLen = 2048
	maxWebhookEvents = 32
	maxEventNameLen  = 64
)

type webhookEndpointJSON struct {
	ID             string   `json:"id"`
	URL            string   `json:"url"`
	Events         []string `json:"events"`
	Active         bool     `json:"active"`
	DisabledReason *string  `json:"disabled_reason"`
	CreatedAt      *string  `json:"created_at"`
	FailingSince   *string  `json:"failing_since"`
}

func toWebhookEndpoint(e *corev1.WebhookEndpoint) webhookEndpointJSON {
	events := e.GetEvents()
	if events == nil {
		events = []string{}
	}
	return webhookEndpointJSON{
		ID: e.GetId(), URL: e.GetUrl(), Events: events, Active: e.GetActive(),
		DisabledReason: nonEmpty(e.GetDisabledReason()), CreatedAt: rfc3339(e.GetCreateTime()),
		FailingSince: rfc3339(e.GetFailingSinceTime()),
	}
}

type webhookDeliveryJSON struct {
	ID           string  `json:"id"`
	EndpointID   string  `json:"endpoint_id"`
	EventID      string  `json:"event_id"`
	EventType    string  `json:"event_type"`
	Status       string  `json:"status"`
	Attempts     int32   `json:"attempts"`
	LastHTTPCode *int32  `json:"last_http_code"`
	NextRetryAt  *string `json:"next_retry_at"`
	CreatedAt    *string `json:"created_at"`
}

func toWebhookDelivery(d *corev1.WebhookDelivery) webhookDeliveryJSON {
	var code *int32
	if c := d.GetLastHttpCode(); c != 0 {
		code = &c
	}
	return webhookDeliveryJSON{
		ID: d.GetId(), EndpointID: d.GetEndpointId(), EventID: d.GetEventId(), EventType: d.GetEventType(),
		Status: enumName(d.GetStatus().String(), "WEBHOOK_DELIVERY_STATUS_"), Attempts: d.GetAttempts(),
		LastHTTPCode: code, NextRetryAt: rfc3339(d.GetNextRetryTime()), CreatedAt: rfc3339(d.GetCreateTime()),
	}
}

type createWebhookRequest struct {
	URL    string   `json:"url"`
	Events []string `json:"events"`
}

// validateWebhook checks the shape of a create request; the core decides
// which URLs and event names are acceptable.
func validateWebhook(in *createWebhookRequest) (field, msg string) {
	switch {
	case in.URL == "" || len(in.URL) > maxWebhookURLLen || !printableASCII(in.URL):
		return "url", "url is required: an https URL of at most 2048 characters."
	case len(in.Events) == 0 || len(in.Events) > maxWebhookEvents:
		return "events", "events must list between 1 and 32 event types."
	case slices.ContainsFunc(in.Events, func(s string) bool { return s == "" || len(s) > maxEventNameLen || !printableASCII(s) }):
		return "events", "an event type is empty or malformed."
	}
	return "", ""
}

func (a *API) createWebhook(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	var in createWebhookRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if field, msg := validateWebhook(&in); field != "" {
		invalid(w, r, field, msg)
		return
	}
	res, ok := call(a, w, r, &corev1.CreateWebhookEndpointRequest{Url: in.URL, Events: in.Events, IdempotencyKey: key}, a.webhooks.CreateWebhookEndpoint)
	if !ok {
		return
	}
	// The signing secret is shown once: responses are never cached (no-store
	// on every response) and never logged.
	writeJSON(w, r, http.StatusCreated, struct {
		Endpoint      webhookEndpointJSON `json:"endpoint"`
		SigningSecret string              `json:"signing_secret"`
	}{toWebhookEndpoint(res.GetEndpoint()), res.GetSigningSecret()})
}

func (a *API) listWebhooks(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListWebhookEndpointsRequest{Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor}}, a.webhooks.ListWebhookEndpoints)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetEndpoints(), toWebhookEndpoint), res.GetPage().GetNextPageToken()))
}

func (a *API) deleteWebhook(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	if _, ok := call(a, w, r, &corev1.DeleteWebhookEndpointRequest{EndpointId: id, IdempotencyKey: key}, a.webhooks.DeleteWebhookEndpoint); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) listWebhookDeliveries(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListWebhookDeliveriesRequest{
		EndpointId: id, Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor},
	}, a.webhooks.ListWebhookDeliveries)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetDeliveries(), toWebhookDelivery), res.GetPage().GetNextPageToken()))
}

func (a *API) replayWebhookDelivery(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ReplayWebhookDeliveryRequest{DeliveryId: id, IdempotencyKey: key}, a.webhooks.ReplayWebhookDelivery)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusAccepted, toWebhookDelivery(res.GetDelivery()))
}
