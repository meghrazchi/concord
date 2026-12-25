package webhook

import (
	"context"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// PlanEvents is the ports.PlanEvents that turns a plan change into the
// plan.changed customer webhook (docs/API.md §5), whoever made the change:
// staff, the billing provider or the restriction for non-payment. It enqueues
// through Fanout.Publish in the change's own transaction.
type PlanEvents struct {
	Fanout *Fanout
}

var _ ports.PlanEvents = PlanEvents{}

// PlanChanged implements ports.PlanEvents.
func (e PlanEvents) PlanChanged(ctx context.Context, tx ports.Stores, change model.PlanChange) error {
	eventUUID, err := e.Fanout.ids.NewUUID()
	if err != nil {
		return fmt.Errorf("webhook: plan event id: %w", err)
	}
	event := model.OrgEvent{
		ID: model.NewEventID(eventUUID), Type: model.WebhookPlanChanged, OccurredAt: change.At,
		Data: map[string]any{"plan": change.To, "previous_plan": change.From},
	}
	return e.Fanout.Publish(ctx, tx, change.OrgID, []model.OrgEvent{event})
}
