package webhook

import (
	"context"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// DomainEvents is the ports.DomainEvents that turns domain status transitions
// into customer webhooks: a domain that becomes active is domain.verified,
// one that becomes degraded_dns is domain.dns_degraded, one the drift loop
// pauses because its ownership record stayed missing is
// domain.ownership_lost, and a domain that ends (released after the polling
// window, taken over by proof, moved by staff) is domain.released or
// domain.taken_over (docs/API.md §5). Other transitions (paused by the
// customer, suspended) have no documented webhook.
//
// It enqueues through Fanout.Publish in the transition's own transaction, so
// a delivery exists exactly when the transition is committed.
type DomainEvents struct {
	Fanout *Fanout
}

var _ ports.DomainEvents = DomainEvents{}

// DomainEventType maps a new domain status to its webhook event type. A
// domain paused because its ownership record stayed missing is
// domain.ownership_lost; a pause the customer asked for has no webhook.
func DomainEventType(to model.DomainStatus, pausedReason string) (model.WebhookEventType, bool) {
	switch {
	case to == model.DomainActive:
		return model.WebhookDomainVerified, true
	case to == model.DomainDegradedDNS:
		return model.WebhookDomainDegraded, true
	case to == model.DomainPaused && pausedReason == model.PausedOwnershipLost:
		return model.WebhookDomainOwnerLost, true
	default:
		return "", false
	}
}

// DomainEndEventType maps the reason a domain ended to its webhook event
// type: released after the polling window is domain.released; taken over by
// another organization's proof, or moved by staff, is domain.taken_over.
func DomainEndEventType(reason model.DomainEndReason) (model.WebhookEventType, bool) {
	switch reason {
	case model.DomainReleased:
		return model.WebhookDomainReleased, true
	case model.DomainTakenOver, model.DomainTransferred:
		return model.WebhookDomainTakenOver, true
	default:
		return "", false
	}
}

// DomainEnded implements ports.DomainEvents. The event names the domain and
// the cause and nothing about any other organization.
func (e DomainEvents) DomainEnded(ctx context.Context, tx ports.Stores, end model.DomainEnd) error {
	eventType, ok := DomainEndEventType(end.Reason)
	if !ok {
		return nil
	}
	eventUUID, err := e.Fanout.ids.NewUUID()
	if err != nil {
		return fmt.Errorf("webhook: domain event id: %w", err)
	}
	event := model.OrgEvent{
		ID: model.NewEventID(eventUUID), Type: eventType, OccurredAt: end.At,
		Data: map[string]any{"domain_id": string(end.DomainID), "domain": end.Name, "reason": string(end.Reason)},
	}
	return e.Fanout.Publish(ctx, tx, end.OrgID, []model.OrgEvent{event})
}

// DomainStatusChanged implements ports.DomainEvents.
func (e DomainEvents) DomainStatusChanged(ctx context.Context, tx ports.Stores, change model.DomainStatusChange) error {
	eventType, ok := DomainEventType(change.Domain.Status, change.Domain.PausedReason)
	if !ok || change.From == change.Domain.Status {
		return nil
	}
	eventUUID, err := e.Fanout.ids.NewUUID()
	if err != nil {
		return fmt.Errorf("webhook: domain event id: %w", err)
	}
	event := model.OrgEvent{
		ID: model.NewEventID(eventUUID), Type: eventType, OccurredAt: change.At,
		Data: map[string]any{
			"domain_id": string(change.Domain.ID), "domain": change.Domain.Name,
			"status": string(change.Domain.Status), "previous_status": string(change.From),
		},
	}
	return e.Fanout.Publish(ctx, tx, change.Domain.OrgID, []model.OrgEvent{event})
}
