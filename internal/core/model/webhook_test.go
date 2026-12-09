package model

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWebhookEventTypes(t *testing.T) {
	t.Parallel()
	all := WebhookEventTypes()
	require.Len(t, all, 14)
	for _, e := range all {
		assert.True(t, e.Valid(), e)
	}
	assert.False(t, WebhookEventType("email.nope").Valid())
	all[0] = "changed"
	assert.Equal(t, WebhookEmailQueued, WebhookEventTypes()[0], "a copy")

	for ev, want := range map[EventType]WebhookEventType{
		EventQueued: WebhookEmailQueued, EventSent: WebhookEmailSent, EventDelivered: WebhookEmailDelivered,
		EventDeferred: WebhookEmailDeferred, EventBounced: WebhookEmailBounced, EventComplained: WebhookEmailComplained,
		EventUnsubscribed: WebhookEmailUnsubscribed, EventOpened: WebhookEmailOpened, EventClicked: WebhookEmailClicked,
	} {
		got, ok := WebhookEventFor(ev)
		assert.True(t, ok, ev)
		assert.Equal(t, want, got)
	}
	for _, ev := range []EventType{EventRejected, EventSuppressed, "x"} {
		_, ok := WebhookEventFor(ev)
		assert.False(t, ok, ev)
	}
}

func TestWebhookStatusesAndSubscription(t *testing.T) {
	t.Parallel()
	for _, s := range []WebhookDeliveryStatus{WebhookPending, WebhookDelivered, WebhookRetrying, WebhookDLQ} {
		assert.True(t, s.Valid(), s)
	}
	assert.False(t, WebhookDeliveryStatus("x").Valid())
	assert.True(t, WebhookPending.Due())
	assert.True(t, WebhookRetrying.Due())
	assert.False(t, WebhookDelivered.Due())
	assert.False(t, WebhookDLQ.Due())
	e := WebhookEndpoint{Events: []WebhookEventType{WebhookEmailSent}}
	assert.True(t, e.Subscribed(WebhookEmailSent))
	assert.False(t, e.Subscribed(WebhookEmailBounced))
}

func TestCheckWebhookEntities(t *testing.T) {
	t.Parallel()
	org := OrgID("org_x")
	now := time.Now()
	ok := WebhookEndpoint{ID: "whk_x", OrgID: org, URL: "https://x", Events: []WebhookEventType{WebhookEmailSent}, SecretSealed: []byte{1}, CreatedAt: now}
	require.NoError(t, CheckWebhookEndpoint(org, &ok))
	for _, mutate := range []func(*WebhookEndpoint){
		func(e *WebhookEndpoint) { e.ID = "" },
		func(e *WebhookEndpoint) { e.OrgID = "org_y" },
		func(e *WebhookEndpoint) { e.Events = nil },
		func(e *WebhookEndpoint) { e.Events = []WebhookEventType{"bad"} },
		func(e *WebhookEndpoint) { e.Events = []WebhookEventType{WebhookEmailSent, WebhookEmailSent} },
		func(e *WebhookEndpoint) { e.SecretSealed = nil },
		func(e *WebhookEndpoint) { e.CreatedAt = time.Time{} },
	} {
		e := ok
		mutate(&e)
		require.ErrorIs(t, CheckWebhookEndpoint(org, &e), ErrInvalid)
	}
	require.ErrorIs(t, CheckWebhookEndpoint("", &ok), ErrInvalid)

	isObj := func(b []byte) bool { return bytes.HasPrefix(b, []byte("{")) }
	delivery := WebhookDelivery{
		ID: "whd_x", OrgID: org, EndpointID: "whk_x", EventID: "evt_x", EventType: WebhookEmailSent,
		Payload: []byte("{}"), Status: WebhookPending, CreatedAt: now, NextRetryAt: now,
	}
	require.NoError(t, CheckWebhookDelivery(org, &delivery, isObj))
	for _, mutate := range []func(*WebhookDelivery){
		func(d *WebhookDelivery) { d.EventID = "" },
		func(d *WebhookDelivery) { d.EventType = "x" },
		func(d *WebhookDelivery) { d.Status = WebhookDLQ },
		func(d *WebhookDelivery) { d.Payload = []byte("[]") },
		func(d *WebhookDelivery) { d.NextRetryAt = time.Time{} },
	} {
		c := delivery
		mutate(&c)
		require.ErrorIs(t, CheckWebhookDelivery(org, &c, isObj), ErrInvalid)
	}

	require.NoError(t, CheckWebhookResult(WebhookResult{Status: WebhookDelivered, Attempt: 1}))
	require.NoError(t, CheckWebhookResult(WebhookResult{Status: WebhookDLQ, Attempt: 2}))
	require.NoError(t, CheckWebhookResult(WebhookResult{Status: WebhookRetrying, NextRetryAt: now, Attempt: 1}))
	require.ErrorIs(t, CheckWebhookResult(WebhookResult{Status: WebhookRetrying, Attempt: 1}), ErrInvalid)
	require.ErrorIs(t, CheckWebhookResult(WebhookResult{Status: WebhookPending, Attempt: 1}), ErrInvalid)
	require.ErrorIs(t, CheckWebhookResult(WebhookResult{Status: WebhookDelivered}), ErrInvalid, "no claimed attempt")
}
