package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	env := newFixture(t)
	fan := NewFanout(env.ids, env.clock)
	require.NoError(t, fan.Publish(t.Context(), env.stores, env.orgA, nil))
	ok := model.OrgEvent{ID: model.NewEventID(env.newID()), Type: model.WebhookSendingPaused, OccurredAt: epoch}
	require.NoError(t, fan.Publish(t.Context(), env.stores, env.orgA, []model.OrgEvent{ok}), "no endpoints: nothing to do")

	delivered := env.endpoint(env.adminA, "email.delivered")
	both := env.endpoint(env.adminA, "email.delivered", "sending.paused")
	env.endpoint(env.adminB, "sending.paused")
	for _, bad := range []model.OrgEvent{
		{ID: "nope", Type: model.WebhookSendingPaused, OccurredAt: epoch},
		{ID: ok.ID, Type: "sending.unknown", OccurredAt: epoch},
		{ID: ok.ID, Type: model.WebhookSendingPaused},
	} {
		require.ErrorIs(t, fan.Publish(t.Context(), env.stores, env.orgA, []model.OrgEvent{bad}), model.ErrInvalid)
	}
	require.NoError(t, fan.Publish(t.Context(), env.stores, env.orgA, []model.OrgEvent{ok, ok}))
	assert.Empty(t, env.deliveries(env.orgA, delivered.Endpoint.ID))
	got := env.deliveries(env.orgA, both.Endpoint.ID)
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
	env := newFixture(t)
	registered := env.endpoint(env.adminA, "email.delivered", "email.queued")
	stores, _ := wrapped(env)
	message := env.message(env.orgA)
	require.NoError(t, stores.Messages.AppendEvents(t.Context(), env.orgA, nil))
	events := []model.Event{env.event(message, model.EventDelivered), env.event(message, model.EventRejected), env.event(message, model.EventSent)}
	require.NoError(t, stores.Messages.AppendEvents(t.Context(), env.orgA, events))
	got := env.deliveries(env.orgA, registered.Endpoint.ID)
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
	assert.Equal(t, string(message.ID), body.Data["message_id"])

	// A failed append stores neither the events nor deliveries.
	bad := env.event(message, model.EventQueued)
	bad.MessageID = model.NewMessageID(env.newID())
	require.Error(t, stores.Messages.AppendEvents(t.Context(), env.orgA, []model.Event{env.event(message, model.EventQueued), bad}))
	assert.Len(t, env.deliveries(env.orgA, registered.Endpoint.ID), 1)
}

func TestWrapFansOutInsideTheTransaction(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	registered := env.endpoint(env.adminA, "email.sent")
	_, tx := wrapped(env)
	message := env.message(env.orgA)
	boom := errors.New("boom")
	err := tx.InTenantTx(t.Context(), env.orgA, func(ctx context.Context, s ports.Stores) error {
		require.NoError(t, s.Messages.AppendEvents(ctx, env.orgA, []model.Event{env.event(message, model.EventSent)}))
		return boom
	})
	require.ErrorIs(t, err, boom)
	assert.Empty(t, env.deliveries(env.orgA, registered.Endpoint.ID), "the deliveries roll back with the event")
	page, err := env.stores.Messages.ListMessageEvents(t.Context(), env.orgA, message.ID, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)

	require.NoError(t, tx.InTenantTx(t.Context(), env.orgA, func(ctx context.Context, s ports.Stores) error {
		return s.Messages.AppendEvents(ctx, env.orgA, []model.Event{env.event(message, model.EventSent)})
	}))
	assert.Len(t, env.deliveries(env.orgA, registered.Endpoint.ID), 1)

	// A failed append inside the transaction is returned unchanged.
	err = tx.InTenantTx(t.Context(), env.orgA, func(ctx context.Context, s ports.Stores) error {
		return s.Messages.AppendEvents(ctx, env.orgA, []model.Event{{ID: "evt_x"}})
	})
	require.ErrorIs(t, err, model.ErrInvalid)
	require.Error(t, tx.InTenantTx(t.Context(), env.orgA, nil), "a nil fn is the inner transactor's error")
}

// vanishingStore deletes the endpoint gone right after the first
// ListSubscribedWebhookEndpoints returns it, like a DELETE committed between
// the fan-out's list and its insert; enqueueErr, when set, fails every
// EnqueueWebhookDeliveries call.
type vanishingStore struct {
	ports.WebhookStore
	org        model.OrgID
	gone       model.WebhookEndpointID
	deleted    bool
	enqueueErr error
}

func (s *vanishingStore) ListSubscribedWebhookEndpoints(ctx context.Context, org model.OrgID, types []model.WebhookEventType) ([]model.WebhookEndpoint, error) {
	out, err := s.WebhookStore.ListSubscribedWebhookEndpoints(ctx, org, types)
	if err == nil && !s.deleted && s.gone != "" {
		s.deleted = true
		if derr := s.DeleteWebhookEndpoint(ctx, s.org, s.gone); derr != nil {
			return nil, derr
		}
	}
	return out, err
}

func (s *vanishingStore) EnqueueWebhookDeliveries(ctx context.Context, org model.OrgID, ds []model.WebhookDelivery) error {
	if s.enqueueErr != nil {
		return s.enqueueErr
	}
	return s.WebhookStore.EnqueueWebhookDeliveries(ctx, org, ds)
}

// TestPublishSkipsAnEndpointDeletedDuringTheFanOut is the regression test
// for a DELETE racing the fan-out: the vanished endpoint is skipped, the
// others still get their deliveries, and the message write succeeds (an
// ErrNotFound here made the outbox relay bounce delivered mail).
func TestPublishSkipsAnEndpointDeletedDuringTheFanOut(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	gone := env.endpoint(env.adminA, "email.sent")
	kept := env.endpoint(env.adminA, "email.sent")
	stores := env.stores
	stores.Webhooks = &vanishingStore{WebhookStore: env.stores.Webhooks, org: env.orgA, gone: gone.Endpoint.ID}
	event := model.OrgEvent{ID: model.NewEventID(env.newID()), Type: model.WebhookEmailSent, OccurredAt: epoch}

	require.NoError(t, NewFanout(env.ids, env.clock).Publish(t.Context(), stores, env.orgA, []model.OrgEvent{event}))
	got := env.deliveries(env.orgA, kept.Endpoint.ID)
	require.Len(t, got, 1, "the remaining endpoint still gets the event")
	assert.Equal(t, event.ID, got[0].EventID)
	_, err := env.stores.Webhooks.GetWebhookEndpoint(t.Context(), env.orgA, gone.Endpoint.ID)
	require.ErrorIs(t, err, model.ErrNotFound)

	// The only endpoint vanishing leaves nothing to deliver.
	f2 := newFixture(t)
	only := f2.endpoint(f2.adminA, "email.sent")
	stores2 := f2.stores
	stores2.Webhooks = &vanishingStore{WebhookStore: f2.stores.Webhooks, org: f2.orgA, gone: only.Endpoint.ID}
	require.NoError(t, NewFanout(f2.ids, f2.clock).Publish(t.Context(), stores2, f2.orgA, []model.OrgEvent{event}))
}

// TestPublishStoreFailuresAreNeverPermanent checks that no fan-out store
// error reaches the send path as ErrNotFound or ErrInvalid, which the
// outbox relay treats as permanent (false bounces).
func TestPublishStoreFailuresAreNeverPermanent(t *testing.T) {
	t.Parallel()
	ev := model.OrgEvent{ID: "", Type: model.WebhookEmailSent, OccurredAt: epoch}
	for name, cause := range map[string]error{
		"not found, endpoint still there": fmt.Errorf("enqueue: %w", model.ErrNotFound),
		"invalid":                         model.Invalid("deliveries", "rejected"),
		"other":                           errors.New("connection reset"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.endpoint(f.adminA, "email.sent")
			ev := ev
			ev.ID = model.NewEventID(f.newID())
			stores := f.stores
			stores.Webhooks = &vanishingStore{WebhookStore: f.stores.Webhooks, enqueueErr: cause}
			err := NewFanout(f.ids, f.clock).Publish(t.Context(), stores, f.orgA, []model.OrgEvent{ev})
			require.ErrorIs(t, err, model.ErrUnavailable)
			require.NotErrorIs(t, err, model.ErrNotFound)
			require.NotErrorIs(t, err, model.ErrInvalid)
		})
	}
}

// failingList fails ListSubscribedWebhookEndpoints with ErrNotFound.
type failingList struct{ ports.WebhookStore }

func (failingList) ListSubscribedWebhookEndpoints(context.Context, model.OrgID, []model.WebhookEventType) ([]model.WebhookEndpoint, error) {
	return nil, fmt.Errorf("list: %w", model.ErrNotFound)
}

// failingTx runs transactions whose WebhookStore is failingList.
type failingTx struct{ ports.Transactor }

func (t failingTx) InTenantTx(ctx context.Context, org model.OrgID, fn func(context.Context, ports.Stores) error) error {
	return t.Transactor.InTenantTx(ctx, org, func(ctx context.Context, s ports.Stores) error {
		s.Webhooks = failingList{s.Webhooks}
		return fn(ctx, s)
	})
}

func TestWrapReportsFanOutFailuresAsUnavailable(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.endpoint(env.adminA, "email.sent")
	m := env.message(env.orgA)
	stores, tx := NewFanout(env.ids, env.clock).Wrap(env.stores, failingTx{env.mem})
	for name, run := range map[string]func() error{
		"inside a transaction": func() error {
			return tx.InTenantTx(t.Context(), env.orgA, func(ctx context.Context, s ports.Stores) error {
				return s.Messages.AppendEvents(ctx, env.orgA, []model.Event{env.event(m, model.EventSent)})
			})
		},
		"outside a transaction": func() error {
			return stores.Messages.AppendEvents(t.Context(), env.orgA, []model.Event{env.event(m, model.EventSent)})
		},
	} {
		err := run()
		require.ErrorIs(t, err, model.ErrUnavailable, name)
		require.NotErrorIs(t, err, model.ErrNotFound, "the relay must not treat a webhook failure as permanent: %s", name)
	}
}
