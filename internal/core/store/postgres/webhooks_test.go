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
func webhookCalls(ctx context.Context, st ports.Stores, f *fixture, errs map[string]error) {
	w := st.Webhooks
	errs["create endpoint"] = w.CreateWebhookEndpoint(ctx, f.org, f.hook)
	_, errs["get endpoint"] = w.GetWebhookEndpoint(ctx, f.org, f.hook.ID)
	_, errs["list endpoints"] = w.ListWebhookEndpoints(ctx, f.org, model.PageRequest{})
	_, errs["count endpoints"] = w.CountWebhookEndpoints(ctx, f.org)
	_, errs["subscribed"] = w.ListSubscribedWebhookEndpoints(ctx, f.org, []model.WebhookEventType{model.WebhookEmailSent})
	errs["delete endpoint"] = w.DeleteWebhookEndpoint(ctx, f.org, f.hook.ID)
	_, errs["health"] = w.RecordWebhookEndpointHealth(ctx, f.org, f.hook.ID, false, f.now, time.Hour, "r")
	_, errs["enable endpoint"] = w.EnableWebhookEndpoint(ctx, f.org, f.hook.ID)
	errs["enqueue deliveries"] = w.EnqueueWebhookDeliveries(ctx, f.org, []model.WebhookDelivery{f.whd})
	_, errs["get delivery"] = w.GetWebhookDelivery(ctx, f.org, f.whd.ID)
	_, errs["list deliveries"] = w.ListWebhookDeliveries(ctx, f.org, f.hook.ID, model.PageRequest{})
	_, errs["claim deliveries"] = w.ClaimWebhookDeliveries(ctx, f.now, time.Minute, 5)
	_, errs["complete delivery"] = w.CompleteWebhookDelivery(ctx, f.org, f.whd.ID, model.WebhookResult{Status: model.WebhookRetrying, HTTPCode: 500, NextRetryAt: f.now, Attempt: 1})
}

func TestWebhookValidationNeedsNoDatabase(t *testing.T) {
	t.Parallel()
	st := offlineStore(t).Stores().Webhooks
	f := newFixture(t)
	ctx := t.Context()

	bad := f.hook
	bad.Events = nil
	require.ErrorIs(t, st.CreateWebhookEndpoint(ctx, f.org, bad), model.ErrInvalid)
	bad = f.hook
	bad.ID = "whk_bad"
	require.ErrorIs(t, st.CreateWebhookEndpoint(ctx, f.org, bad), model.ErrInvalid)
	_, err := st.GetWebhookEndpoint(ctx, f.org, "whk_bad")
	require.ErrorIs(t, err, model.ErrNotFound, "a malformed id matches nothing")
	_, err = st.GetWebhookDelivery(ctx, f.org, "whd_bad")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = st.ListWebhookDeliveries(ctx, f.org, f.hook.ID, model.PageRequest{Cursor: "!"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = st.ListWebhookEndpoints(ctx, f.org, model.PageRequest{Cursor: "!"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = st.RecordWebhookEndpointHealth(ctx, f.org, f.hook.ID, true, f.now, 0, "")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = st.ClaimWebhookDeliveries(ctx, f.now, 0, 1)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = st.ClaimWebhookDeliveries(ctx, time.Time{}, time.Minute, 1)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = st.CompleteWebhookDelivery(ctx, f.org, f.whd.ID, model.WebhookResult{Status: model.WebhookPending, Attempt: 1})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = st.CompleteWebhookDelivery(ctx, f.org, f.whd.ID, model.WebhookResult{Status: model.WebhookDLQ})
	require.ErrorIs(t, err, model.ErrInvalid, "the claimed attempt is required")
	_, err = st.CompleteWebhookDelivery(ctx, f.org, "whd_bad", model.WebhookResult{Status: model.WebhookDLQ, Attempt: 1})
	require.ErrorIs(t, err, model.ErrNotFound)

	many := make([]model.WebhookDelivery, ports.MaxWebhookDeliveriesPerEnqueue+1)
	require.ErrorIs(t, st.EnqueueWebhookDeliveries(ctx, f.org, many), model.ErrInvalid)
	for name, mutate := range map[string]func(*model.WebhookDelivery){
		"payload":  func(d *model.WebhookDelivery) { d.Payload = []byte(`[]`) },
		"id":       func(d *model.WebhookDelivery) { d.ID = "whd_bad" },
		"event":    func(d *model.WebhookDelivery) { d.EventID = "evt_bad" },
		"endpoint": func(d *model.WebhookDelivery) { d.EndpointID = "whk_bad" },
	} {
		d := f.whd
		mutate(&d)
		err := st.EnqueueWebhookDeliveries(ctx, f.org, []model.WebhookDelivery{d})
		require.Error(t, err, name)
		require.NotErrorIs(t, err, model.ErrUnavailable, name)
	}
	require.NoError(t, st.EnqueueWebhookDeliveries(ctx, f.org, nil), "an empty batch needs no database")
	require.ErrorIs(t, st.DeleteWebhookEndpoint(ctx, f.org, "whk_bad"), model.ErrNotFound)
	_, err = st.EnableWebhookEndpoint(ctx, f.org, "whk_bad")
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestWebhookRowConversions(t *testing.T) {
	t.Parallel()
	id, org, ep, ev := uuid.New(), uuid.New(), uuid.New(), uuid.New()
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
		ID: id, OrgID: org, EndpointID: ep, EventID: ev, EventType: "email.sent", PayloadJson: []byte(`{}`),
		Status: "retrying", Attempts: 3, LastHttpCode: &code, NextRetryAt: &local, CreatedAt: local,
	})
	assert.Equal(t, model.WebhookRetrying, d.Status)
	assert.Equal(t, 3, d.Attempts)
	assert.Equal(t, 503, d.LastHTTPCode)
	assert.Equal(t, model.NewEventID(model.UUID(ev)), d.EventID)
	d = toDelivery(&storedb.WebhookDelivery{ID: id, OrgID: org, EndpointID: ep, EventID: ev, Status: "delivered", CreatedAt: local})
	assert.Zero(t, d.LastHTTPCode)
	assert.True(t, d.NextRetryAt.IsZero())
}
