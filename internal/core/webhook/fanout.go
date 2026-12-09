package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// PayloadVersion is the "version" of every delivery body; it changes only
// when the payload shape changes incompatibly (api-design skill).
const PayloadVersion = "2026-12-01"

// payload is the JSON body of a delivery.
type payload struct {
	ID        model.EventID          `json:"id"`
	Type      model.WebhookEventType `json:"type"`
	Version   string                 `json:"version"`
	CreatedAt string                 `json:"created_at"`
	Data      map[string]any         `json:"data"`
}

// Payload returns the delivery body of ev.
func Payload(ev model.OrgEvent) ([]byte, error) {
	data := ev.Data
	if data == nil {
		data = map[string]any{}
	}
	b, err := json.Marshal(payload{
		ID: ev.ID, Type: ev.Type, Version: PayloadVersion,
		CreatedAt: ev.OccurredAt.UTC().Format(time.RFC3339Nano), Data: data,
	})
	if err != nil {
		return nil, fmt.Errorf("webhook: encoding the %s payload: %w", ev.Type, err)
	}
	return b, nil
}

// MessageEvent converts a message event into the customer-visible event, and
// reports false for events without a documented webhook (rejected,
// suppressed). The event keeps its ID, so a receiver can match a delivery to
// GET /v1/messages/{id}/events.
func MessageEvent(event *model.Event) (model.OrgEvent, bool) {
	eventType, ok := model.WebhookEventFor(event.Type)
	if !ok {
		return model.OrgEvent{}, false
	}
	data := map[string]any{"message_id": string(event.MessageID)}
	if event.Recipient != "" {
		data["recipient"] = event.Recipient
	}
	if event.SMTPCode != 0 {
		data["smtp_code"] = event.SMTPCode
	}
	if event.Detail != "" {
		data["detail"] = event.Detail
	}
	return model.OrgEvent{ID: event.ID, Type: eventType, OccurredAt: event.OccurredAt, Data: data}, true
}

// Fanout turns organization events into webhook deliveries, one per
// subscribed active endpoint, through the stores of the caller's
// transaction: the deliveries commit or roll back with the event
// (transactional outbox). It is safe for concurrent use.
type Fanout struct {
	ids   ports.IDGenerator
	clock ports.Clock
}

// NewFanout returns a Fanout.
func NewFanout(ids ports.IDGenerator, clk ports.Clock) *Fanout { return &Fanout{ids: ids, clock: clk} }

// Publish enqueues deliveries of events for orgID through tx, which must be
// the stores of an open InTenantTx for orgID (or stores whose calls are each
// atomic, in tests). Other producers (domain status changes, circuit
// breakers) call it inside their own transaction.
//
// An endpoint deleted while Publish runs is skipped, not an error: the
// event was recorded and must not fail because a subscriber left (the
// PostgreSQL driver also locks the listed endpoints against deletion until
// the transaction ends). Errors: model.ErrInvalid for an event with a
// malformed ID, an unknown type or a zero OccurredAt; store failures are
// model.ErrUnavailable and never match ErrNotFound or ErrInvalid.
func (f *Fanout) Publish(ctx context.Context, tx ports.Stores, orgID model.OrgID, events []model.OrgEvent) error {
	if len(events) == 0 {
		return nil
	}
	types, err := eventTypes(events)
	if err != nil {
		return err
	}
	endpoints, err := tx.Webhooks.ListSubscribedWebhookEndpoints(ctx, orgID, types)
	if err != nil {
		return storeFailure("subscribed endpoints", err)
	}
	if len(endpoints) == 0 {
		return nil
	}
	var batch []model.WebhookDelivery
	for i := range events {
		if batch, err = f.deliveries(batch, orgID, &events[i], endpoints); err != nil {
			return err
		}
	}
	return enqueue(ctx, tx, orgID, types, batch)
}

// enqueue stores batch in chunks. When a chunk fails with ErrNotFound, an
// endpoint vanished after it was listed: the endpoints are listed again and
// the deliveries not yet stored are retried without the vanished ones. Each
// retry drops at least one endpoint, so the loop ends; a chunk that fails
// again with every endpoint still present is a store failure.
func enqueue(ctx context.Context, tx ports.Stores, orgID model.OrgID, types []model.WebhookEventType, batch []model.WebhookDelivery) error {
	for len(batch) > 0 {
		chunk := batch[:min(len(batch), ports.MaxWebhookDeliveriesPerEnqueue)]
		err := tx.Webhooks.EnqueueWebhookDeliveries(ctx, orgID, chunk)
		if err == nil {
			batch = batch[len(chunk):]
			continue
		}
		if !errors.Is(err, model.ErrNotFound) {
			return storeFailure("enqueue deliveries", err)
		}
		live, lerr := tx.Webhooks.ListSubscribedWebhookEndpoints(ctx, orgID, types)
		if lerr != nil {
			return storeFailure("subscribed endpoints", lerr)
		}
		kept := slices.DeleteFunc(slices.Clone(batch), func(d model.WebhookDelivery) bool {
			return !slices.ContainsFunc(live, func(e model.WebhookEndpoint) bool { return e.ID == d.EndpointID })
		})
		if len(kept) == len(batch) {
			return storeFailure("enqueue deliveries", err)
		}
		batch = kept
	}
	return nil
}

// storeFailure reports a store error of the fan-out as model.ErrUnavailable
// without keeping its chain: a webhook-side ErrNotFound or ErrInvalid must
// never reach a caller that treats those as permanent (the outbox relay
// would bounce mail that was delivered).
func storeFailure(op string, err error) error {
	return fmt.Errorf("webhook: %s: %w: %v", op, model.ErrUnavailable, err) //nolint:errorlint // the cause's chain is dropped on purpose
}

// eventTypes validates events and returns their distinct types.
func eventTypes(events []model.OrgEvent) ([]model.WebhookEventType, error) {
	types := make([]model.WebhookEventType, 0, len(events))
	for i := range events {
		ev := &events[i]
		if _, err := model.ParseEventID(string(ev.ID)); err != nil {
			return nil, fmt.Errorf("webhook: event id: %w", err)
		}
		if !ev.Type.Valid() || ev.OccurredAt.IsZero() {
			return nil, model.Invalid("event", "a documented type and an occurrence time are required")
		}
		if !slices.Contains(types, ev.Type) {
			types = append(types, ev.Type)
		}
	}
	return types, nil
}

// deliveries appends to batch one delivery of event per endpoint subscribed to
// it.
func (f *Fanout) deliveries(batch []model.WebhookDelivery, orgID model.OrgID, event *model.OrgEvent, endpoints []model.WebhookEndpoint) ([]model.WebhookDelivery, error) {
	now := f.clock.Now()
	var body []byte
	for j := range endpoints {
		if !endpoints[j].Subscribed(event.Type) {
			continue
		}
		if body == nil {
			var err error
			if body, err = Payload(*event); err != nil {
				return nil, err
			}
		}
		deliveryUUID, err := f.ids.NewUUID()
		if err != nil {
			return nil, fmt.Errorf("webhook: delivery id: %w", err)
		}
		batch = append(batch, model.WebhookDelivery{
			ID: model.NewWebhookDeliveryID(deliveryUUID), OrgID: orgID, EndpointID: endpoints[j].ID, EventID: event.ID,
			EventType: event.Type, Payload: body, Status: model.WebhookPending, CreatedAt: now, NextRetryAt: now,
		})
	}
	return batch, nil
}

// publishMessageEvents publishes the message events that have a webhook.
func (f *Fanout) publishMessageEvents(ctx context.Context, tx ports.Stores, orgID model.OrgID, events []model.Event) error {
	out := make([]model.OrgEvent, 0, len(events))
	for i := range events {
		if ev, ok := MessageEvent(&events[i]); ok {
			out = append(out, ev)
		}
	}
	if err := f.Publish(ctx, tx, orgID, out); err != nil {
		if errors.Is(err, model.ErrUnavailable) {
			return err
		}
		// Only a malformed event built from a stored message event gets
		// here: a bug, never a reason to treat the message as failed for
		// good.
		return storeFailure("publish message events", err)
	}
	return nil
}

// Wrap returns stores and a Transactor over s and tx whose
// MessageStore.AppendEvents also publishes the appended events, in the same
// transaction: inside InTenantTx through that transaction's stores, and
// outside a transaction by opening one around the append. The composition
// root wraps the drivers once, so every use case that records message
// events (intake, delivery, the outbox relay) fans out without knowing about
// webhooks, and none can forget to.
func (f *Fanout) Wrap(s ports.Stores, tx ports.Transactor) (ports.Stores, ports.Transactor) {
	s.Messages = &outsideTx{MessageStore: s.Messages, tx: tx, fan: f}
	return s, &fanTx{inner: tx, fan: f}
}

// outsideTx is the MessageStore of the wrapped stores outside transactions.
type outsideTx struct {
	ports.MessageStore
	tx  ports.Transactor
	fan *Fanout
}

// AppendEvents appends and publishes in one tenant transaction.
func (o *outsideTx) AppendEvents(ctx context.Context, orgID model.OrgID, events []model.Event) error {
	if len(events) == 0 {
		return o.MessageStore.AppendEvents(ctx, orgID, events) //nolint:wrapcheck // the port's own error
	}
	return o.tx.InTenantTx(ctx, orgID, func(ctx context.Context, tx ports.Stores) error { //nolint:wrapcheck // the port's own error
		if err := tx.Messages.AppendEvents(ctx, orgID, events); err != nil {
			return err //nolint:wrapcheck // the port's own error, unchanged
		}
		return o.fan.publishMessageEvents(ctx, tx, orgID, events)
	})
}

// fanTx is the wrapped Transactor.
type fanTx struct {
	inner ports.Transactor
	fan   *Fanout
}

// InTenantTx implements ports.Transactor.
func (t *fanTx) InTenantTx(ctx context.Context, orgID model.OrgID, fn func(ctx context.Context, tx ports.Stores) error) error {
	if fn == nil {
		return t.inner.InTenantTx(ctx, orgID, nil) //nolint:wrapcheck // the port's own error
	}
	return t.inner.InTenantTx(ctx, orgID, func(ctx context.Context, tx ports.Stores) error { //nolint:wrapcheck // the port's own error
		wrapped := tx
		wrapped.Messages = &inTx{MessageStore: tx.Messages, stores: tx, fan: t.fan}
		return fn(ctx, wrapped)
	})
}

// inTx is the MessageStore of a wrapped transaction.
type inTx struct {
	ports.MessageStore
	stores ports.Stores
	fan    *Fanout
}

// AppendEvents appends and publishes in the open transaction.
func (m *inTx) AppendEvents(ctx context.Context, orgID model.OrgID, events []model.Event) error {
	if err := m.MessageStore.AppendEvents(ctx, orgID, events); err != nil {
		return err //nolint:wrapcheck // the port's own error, unchanged
	}
	return m.fan.publishMessageEvents(ctx, m.stores, orgID, events)
}
