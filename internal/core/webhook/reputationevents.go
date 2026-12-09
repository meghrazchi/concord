package webhook

import (
	"context"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// ReputationEvents is the ports.ReputationEvents that turns circuit-breaker
// transitions into customer webhooks (docs/API.md §5): a breaker that
// opens (sending paused) is sending.paused; one that leaves the open state
// (half-open at a reduced rate, or closed by an operator) is
// sending.resumed. Warnings and the half-open to closed step have no
// webhook; they are audited.
type ReputationEvents struct {
	Fanout *Fanout
}

var _ ports.ReputationEvents = ReputationEvents{}

// BreakerEventType maps a breaker transition to its webhook event type.
func BreakerEventType(from, to model.BreakerState) (model.WebhookEventType, bool) {
	switch {
	case to == model.BreakerOpen && from != model.BreakerOpen:
		return model.WebhookSendingPaused, true
	case from == model.BreakerOpen && to != model.BreakerOpen:
		return model.WebhookSendingResumed, true
	default:
		return "", false
	}
}

// BreakerChanged implements ports.ReputationEvents.
func (e ReputationEvents) BreakerChanged(ctx context.Context, tx ports.Stores, change model.BreakerChange) error {
	breaker := change.Breaker
	eventType, ok := BreakerEventType(change.From, breaker.State)
	if !ok || breaker.Subject.OrgID == "" {
		return nil
	}
	eventUUID, err := e.Fanout.ids.NewUUID()
	if err != nil {
		return fmt.Errorf("webhook: breaker event id: %w", err)
	}
	data := map[string]any{
		"scope": string(breaker.Subject.Scope), "state": string(breaker.State), "previous_state": string(change.From),
		"cause": string(breaker.Cause), "review_required": breaker.ReviewRequired,
	}
	if breaker.Subject.Stream != model.StreamAll {
		data["stream"] = string(breaker.Subject.Stream)
	}
	if breaker.Subject.DomainID != "" {
		data["domain_id"] = string(breaker.Subject.DomainID)
	}
	if breaker.State == model.BreakerOpen && !breaker.ReviewRequired && !breaker.CooldownUntil.IsZero() {
		data["cooldown_until"] = breaker.CooldownUntil.UTC().Format(time.RFC3339)
	}
	event := model.OrgEvent{ID: model.NewEventID(eventUUID), Type: eventType, OccurredAt: change.At, Data: data}
	return e.Fanout.Publish(ctx, tx, breaker.Subject.OrgID, []model.OrgEvent{event})
}

// NoReputationEvents is the ports.ReputationEvents used when webhooks are
// disabled: transitions are only audited.
type NoReputationEvents struct{}

// BreakerChanged implements ports.ReputationEvents.
func (NoReputationEvents) BreakerChanged(context.Context, ports.Stores, model.BreakerChange) error {
	return nil
}
