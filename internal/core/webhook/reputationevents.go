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
func (e ReputationEvents) BreakerChanged(ctx context.Context, tx ports.Stores, c model.BreakerChange) error {
	b := c.Breaker
	t, ok := BreakerEventType(c.From, b.State)
	if !ok || b.Subject.OrgID == "" {
		return nil
	}
	u, err := e.Fanout.ids.NewUUID()
	if err != nil {
		return fmt.Errorf("webhook: breaker event id: %w", err)
	}
	data := map[string]any{
		"scope": string(b.Subject.Scope), "state": string(b.State), "previous_state": string(c.From),
		"cause": string(b.Cause), "review_required": b.ReviewRequired,
	}
	if b.Subject.Stream != model.StreamAll {
		data["stream"] = string(b.Subject.Stream)
	}
	if b.Subject.DomainID != "" {
		data["domain_id"] = string(b.Subject.DomainID)
	}
	if b.State == model.BreakerOpen && !b.ReviewRequired && !b.CooldownUntil.IsZero() {
		data["cooldown_until"] = b.CooldownUntil.UTC().Format(time.RFC3339)
	}
	ev := model.OrgEvent{ID: model.NewEventID(u), Type: t, OccurredAt: c.At, Data: data}
	return e.Fanout.Publish(ctx, tx, b.Subject.OrgID, []model.OrgEvent{ev})
}

// NoReputationEvents is the ports.ReputationEvents used when webhooks are
// disabled: transitions are only audited.
type NoReputationEvents struct{}

// BreakerChanged implements ports.ReputationEvents.
func (NoReputationEvents) BreakerChanged(context.Context, ports.Stores, model.BreakerChange) error {
	return nil
}
