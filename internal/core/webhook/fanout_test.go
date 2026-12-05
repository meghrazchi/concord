package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func TestPayload(t *testing.T) {
	t.Parallel()
	b, err := Payload(model.OrgEvent{ID: "evt_1", Type: model.WebhookDomainVerified, OccurredAt: epoch})
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"evt_1","type":"domain.verified","version":"2026-12-01","created_at":"2026-12-01T10:00:00Z","data":{}}`, string(b))
	_, err = Payload(model.OrgEvent{Type: model.WebhookDomainVerified, Data: map[string]any{"bad": make(chan int)}})
	require.Error(t, err)
}

func TestMessageEvent(t *testing.T) {
	t.Parallel()
	ev, ok := MessageEvent(&model.Event{ID: "evt_1", MessageID: "msg_1", Type: model.EventBounced, Recipient: "ana@example.org", SMTPCode: 550, Detail: "5.1.1", OccurredAt: epoch})
	require.True(t, ok)
	assert.Equal(t, model.WebhookEmailBounced, ev.Type)
	assert.Equal(t, map[string]any{"message_id": "msg_1", "recipient": "ana@example.org", "smtp_code": 550, "detail": "5.1.1"}, ev.Data)
	ev, ok = MessageEvent(&model.Event{ID: "evt_2", MessageID: "msg_1", Type: model.EventQueued, OccurredAt: epoch})
	require.True(t, ok)
	assert.Equal(t, map[string]any{"message_id": "msg_1"}, ev.Data)
	_, ok = MessageEvent(&model.Event{Type: model.EventRejected})
	assert.False(t, ok, "rejected has no webhook")
}

func TestPublishValidatesAndFiltersBySubscription(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	fan := NewFanout(f.ids, f.clock)
	require.NoError(t, fan.Publish(t.Context(), f.stores, f.orgA, nil))
	ok := model.OrgEvent{ID: model.NewEventID(f.newID()), Type: model.WebhookSendingPaused, OccurredAt: epoch}
	require.NoError(t, fan.Publish(t.Context(), f.stores, f.orgA, []model.OrgEvent{ok}), "no endpoints: nothing to do")

	delivered := f.endpoint(f.adminA, "email.delivered")
	both := f.endpoint(f.adminA, "email.delivered", "sending.paused")
	f.endpoint(f.adminB, "sending.paused")
	for _, bad := range []model.OrgEvent{
		{ID: "nope", Type: model.WebhookSendingPaused, OccurredAt: epoch},
		{ID: ok.ID, Type: "sending.unknown", OccurredAt: epoch},
		{ID: ok.ID, Type: model.WebhookSendingPaused},
	} {
		require.ErrorIs(t, fan.Publish(t.Context(), f.stores, f.orgA, []model.OrgEvent{bad}), model.ErrInvalid)
	}
	require.NoError(t, fan.Publish(t.Context(), f.stores, f.orgA, []model.OrgEvent{ok, ok}))
	assert.Empty(t, f.deliveries(f.orgA, delivered.Endpoint.ID))
	got := f.deliveries(f.orgA, both.Endpoint.ID)
	require.Len(t, got, 2)
	assert.Equal(t, ok.ID, got[0].EventID)
	assert.Equal(t, model.WebhookPending, got[0].Status)
	var body map[string]any
	require.NoError(t, json.Unmarshal(got[0].Payload, &body))
	assert.Equal(t, "sending.paused", body["type"])
}

// wrapped returns the fan-out decorated stores and transactor of f.
func wrapped(f *fixture) (ports.Stores, ports.Transactor) {
	return NewFanout(f.ids, f.clock).Wrap(f.stores, f.mem)
}

func TestWrapFansOutOutsideTransactions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.endpoint(f.adminA, "email.delivered", "email.queued")
	stores, _ := wrapped(f)
	m := f.message(f.orgA)
	require.NoError(t, stores.Messages.AppendEvents(t.Context(), f.orgA, nil))
	events := []model.Event{f.event(m, model.EventDelivered), f.event(m, model.EventRejected), f.event(m, model.EventSent)}
	require.NoError(t, stores.Messages.AppendEvents(t.Context(), f.orgA, events))
	got := f.deliveries(f.orgA, c.Endpoint.ID)
	require.Len(t, got, 1, "only subscribed, documented events fan out")
	assert.Equal(t, events[0].ID, got[0].EventID)
	var body struct {
		ID   string         `json:"id"`
		Type string         `json:"type"`
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(got[0].Payload, &body))
	assert.Equal(t, string(events[0].ID), body.ID)
	assert.Equal(t, "email.delivered", body.Type)
	assert.Equal(t, string(m.ID), body.Data["message_id"])

	// A failed append stores neither the events nor deliveries.
	bad := f.event(m, model.EventQueued)
	bad.MessageID = model.NewMessageID(f.newID())
	require.Error(t, stores.Messages.AppendEvents(t.Context(), f.orgA, []model.Event{f.event(m, model.EventQueued), bad}))
	assert.Len(t, f.deliveries(f.orgA, c.Endpoint.ID), 1)
}

func TestWrapFansOutInsideTheTransaction(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.endpoint(f.adminA, "email.sent")
	_, tx := wrapped(f)
	m := f.message(f.orgA)
	boom := errors.New("boom")
	err := tx.InTenantTx(t.Context(), f.orgA, func(ctx context.Context, s ports.Stores) error {
		require.NoError(t, s.Messages.AppendEvents(ctx, f.orgA, []model.Event{f.event(m, model.EventSent)}))
		return boom
	})
	require.ErrorIs(t, err, boom)
	assert.Empty(t, f.deliveries(f.orgA, c.Endpoint.ID), "the deliveries roll back with the event")
	page, err := f.stores.Messages.ListMessageEvents(t.Context(), f.orgA, m.ID, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)

	require.NoError(t, tx.InTenantTx(t.Context(), f.orgA, func(ctx context.Context, s ports.Stores) error {
		return s.Messages.AppendEvents(ctx, f.orgA, []model.Event{f.event(m, model.EventSent)})
	}))
	assert.Len(t, f.deliveries(f.orgA, c.Endpoint.ID), 1)

	// A failed append inside the transaction is returned unchanged.
	err = tx.InTenantTx(t.Context(), f.orgA, func(ctx context.Context, s ports.Stores) error {
		return s.Messages.AppendEvents(ctx, f.orgA, []model.Event{{ID: "evt_x"}})
	})
	require.ErrorIs(t, err, model.ErrInvalid)
	require.Error(t, tx.InTenantTx(t.Context(), f.orgA, nil), "a nil fn is the inner transactor's error")
}
