package webhook

import (
	"context"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// DomainEvents is the ports.DomainEvents that turns domain status transitions
// into customer webhooks: a domain that becomes active is domain.verified,
// one that becomes degraded_dns is domain.dns_degraded (docs/API.md §5).
// Other transitions (paused, suspended) have no documented webhook.
//
// It enqueues through Fanout.Publish in the transition's own transaction, so
// a delivery exists exactly when the transition is committed.
type DomainEvents struct {
	Fanout *Fanout
}

var _ ports.DomainEvents = DomainEvents{}

// DomainEventType maps a new domain status to its webhook event type.
func DomainEventType(to model.DomainStatus) (model.WebhookEventType, bool) {
	switch to {
	case model.DomainActive:
		return model.WebhookDomainVerified, true
	case model.DomainDegradedDNS:
		return model.WebhookDomainDegraded, true
	default:
		return "", false
	}
}

// DomainStatusChanged implements ports.DomainEvents.
func (e DomainEvents) DomainStatusChanged(ctx context.Context, tx ports.Stores, c model.DomainStatusChange) error {
	t, ok := DomainEventType(c.Domain.Status)
	if !ok || c.From == c.Domain.Status {
		return nil
	}
	u, err := e.Fanout.ids.NewUUID()
	if err != nil {
		return fmt.Errorf("webhook: domain event id: %w", err)
	}
	ev := model.OrgEvent{
		ID: model.NewEventID(u), Type: t, OccurredAt: c.At,
		Data: map[string]any{
			"domain_id": string(c.Domain.ID), "domain": c.Domain.Name,
			"status": string(c.Domain.Status), "previous_status": string(c.From),
		},
	}
	return e.Fanout.Publish(ctx, tx, c.Domain.OrgID, []model.OrgEvent{ev})
}
