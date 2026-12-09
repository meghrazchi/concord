package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// webhookCalls runs every ports.WebhookStore method once (see calls).
func webhookCalls(ctx context.Context, st ports.Stores, fixture *fixture, errs map[string]error) {
	webhooks := st.Webhooks
	errs["create endpoint"] = webhooks.CreateWebhookEndpoint(ctx, fixture.org, fixture.hook)
	_, errs["get endpoint"] = webhooks.GetWebhookEndpoint(ctx, fixture.org, fixture.hook.ID)
	_, errs["list endpoints"] = webhooks.ListWebhookEndpoints(ctx, fixture.org, model.PageRequest{})
	_, errs["count endpoints"] = webhooks.CountWebhookEndpoints(ctx, fixture.org)
	_, errs["subscribed"] = webhooks.ListSubscribedWebhookEndpoints(ctx, fixture.org, []model.WebhookEventType{model.WebhookEmailSent})
	errs["delete endpoint"] = webhooks.DeleteWebhookEndpoint(ctx, fixture.org, fixture.hook.ID)
	_, errs["health"] = webhooks.RecordWebhookEndpointHealth(ctx, fixture.org, fixture.hook.ID, false, fixture.now, time.Hour, "r")
	_, errs["enable endpoint"] = webhooks.EnableWebhookEndpoint(ctx, fixture.org, fixture.hook.ID)
	errs["enqueue deliveries"] = webhooks.EnqueueWebhookDeliveries(ctx, fixture.org, []model.WebhookDelivery{fixture.whd})
	_, errs["get delivery"] = webhooks.GetWebhookDelivery(ctx, fixture.org, fixture.whd.ID)
	_, errs["list deliveries"] = webhooks.ListWebhookDeliveries(ctx, fixture.org, fixture.hook.ID, model.PageRequest{})
	_, errs["claim deliveries"] = webhooks.ClaimWebhookDeliveries(ctx, fixture.now, time.Minute, 5)
	_, errs["complete delivery"] = webhooks.CompleteWebhookDelivery(ctx, fixture.org, fixture.whd.ID, model.WebhookResult{Status: model.WebhookRetrying, HTTPCode: 500, NextRetryAt: fixture.now, Attempt: 1})
}

func TestWebhookValidationNeedsNoDatabase(t *testing.T) {
	t.Parallel()
	webhooks := offlineStore(t).Stores().Webhooks
	fixture := newFixture(t)
	ctx := t.Context()

	bad := fixture.hook
	bad.Events = nil
	require.ErrorIs(t, webhooks.CreateWebhookEndpoint(ctx, fixture.org, bad), model.ErrInvalid)
	bad = fixture.hook
	bad.ID = "whk_bad"
	require.ErrorIs(t, webhooks.CreateWebhookEndpoint(ctx, fixture.org, bad), model.ErrInvalid)
	_, err := webhooks.GetWebhookEndpoint(ctx, fixture.org, "whk_bad")
	require.ErrorIs(t, err, model.ErrNotFound, "a malformed id matches nothing")
	_, err = webhooks.GetWebhookDelivery(ctx, fixture.org, "whd_bad")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = webhooks.ListWebhookDeliveries(ctx, fixture.org, fixture.hook.ID, model.PageRequest{Cursor: "!"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = webhooks.ListWebhookEndpoints(ctx, fixture.org, model.PageRequest{Cursor: "!"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = webhooks.RecordWebhookEndpointHealth(ctx, fixture.org, fixture.hook.ID, true, fixture.now, 0, "")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = webhooks.ClaimWebhookDeliveries(ctx, fixture.now, 0, 1)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = webhooks.ClaimWebhookDeliveries(ctx, time.Time{}, time.Minute, 1)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = webhooks.CompleteWebhookDelivery(ctx, fixture.org, fixture.whd.ID, model.WebhookResult{Status: model.WebhookPending, Attempt: 1})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = webhooks.CompleteWebhookDelivery(ctx, fixture.org, fixture.whd.ID, model.WebhookResult{Status: model.WebhookDLQ})
	require.ErrorIs(t, err, model.ErrInvalid, "the claimed attempt is required")
	_, err = webhooks.CompleteWebhookDelivery(ctx, fixture.org, "whd_bad", model.WebhookResult{Status: model.WebhookDLQ, Attempt: 1})
	require.ErrorIs(t, err, model.ErrNotFound)

	many := make([]model.WebhookDelivery, ports.MaxWebhookDeliveriesPerEnqueue+1)
	require.ErrorIs(t, webhooks.EnqueueWebhookDeliveries(ctx, fixture.org, many), model.ErrInvalid)
	for name, mutate := range map[string]func(*model.WebhookDelivery){
		"payload":  func(d *model.WebhookDelivery) { d.Payload = []byte(`[]`) },
		"id":       func(d *model.WebhookDelivery) { d.ID = "whd_bad" },
		"event":    func(d *model.WebhookDelivery) { d.EventID = "evt_bad" },
		"endpoint": func(d *model.WebhookDelivery) { d.EndpointID = "whk_bad" },
	} {
		d := fixture.whd
		mutate(&d)
		err := webhooks.EnqueueWebhookDeliveries(ctx, fixture.org, []model.WebhookDelivery{d})
		require.Error(t, err, name)
		require.NotErrorIs(t, err, model.ErrUnavailable, name)
	}
	require.NoError(t, webhooks.EnqueueWebhookDeliveries(ctx, fixture.org, nil), "an empty batch needs no database")
	require.ErrorIs(t, webhooks.DeleteWebhookEndpoint(ctx, fixture.org, "whk_bad"), model.ErrNotFound)
	_, err = webhooks.EnableWebhookEndpoint(ctx, fixture.org, "whk_bad")
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestWebhookRowConversions(t *testing.T) {
	t.Parallel()
	id, org, endpointID, eventID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	local := time.Date(2026, 1, 2, 3, 4, 5, 6000, time.FixedZone("x", 7200))
	reason := "failing"
	e := toEndpoint(&storedb.WebhookEndpoint{
		ID: id, OrgID: org, Url: "https://x.example", Events: []string{"email.sent"}, SigningSecretEnc: []byte{1},
		IsActive: false, DisabledReason: &reason, FailingSince: &local, CreatedAt: local,
	})
	assert.Equal(t, []model.WebhookEventType{model.WebhookEmailSent}, e.Events)
	assert.Equal(t, "failing", e.DisabledReason)
	assert.Equal(t, time.UTC, e.FailingSince.Location())
	assert.Equal(t, time.UTC, e.CreatedAt.Location())
	code := int64(503)
	d := toDelivery(&storedb.WebhookDelivery{
		ID: id, OrgID: org, EndpointID: endpointID, EventID: eventID, EventType: "email.sent", PayloadJson: []byte(`{}`),
		Status: "retrying", Attempts: 3, LastHttpCode: &code, NextRetryAt: &local, CreatedAt: local,
	})
	assert.Equal(t, model.WebhookRetrying, d.Status)
	assert.Equal(t, 3, d.Attempts)
	assert.Equal(t, 503, d.LastHTTPCode)
	assert.Equal(t, model.NewEventID(model.UUID(eventID)), d.EventID)
	d = toDelivery(&storedb.WebhookDelivery{ID: id, OrgID: org, EndpointID: endpointID, EventID: eventID, Status: "delivered", CreatedAt: local})
	assert.Zero(t, d.LastHTTPCode)
	assert.True(t, d.NextRetryAt.IsZero())
}
