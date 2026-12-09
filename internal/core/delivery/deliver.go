package delivery

import (
	"context"
	"errors"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Attempt describes one queue delivery attempt (DeliveryService).
type Attempt struct {
	// Number is the queue's attempt counter, starting at 1.
	Number int
	// Final is set when the queue will not retry: deferred recipients are
	// then bounced instead of left pending.
	Final bool
}

// Result is the outcome of Deliver.
type Result struct {
	// Sent, Delivered, Deferred, Bounced and Complained count the events
	// recorded by the attempt, by type.
	Sent, Delivered, Deferred, Bounced, Complained int
	// Retry asks the queue to try again later.
	Retry bool
	// GaveUp reports that the pending recipients were bounced because the
	// attempt was final or the message can never be delivered.
	GaveUp bool
}

func (r *Result) add(events []model.Event) {
	for i := range events {
		switch events[i].Type {
		case model.EventSent:
			r.Sent++
		case model.EventDelivered:
			r.Delivered++
		case model.EventDeferred:
			r.Deferred++
		case model.EventBounced:
			r.Bounced++
		case model.EventComplained:
			r.Complained++
		case model.EventQueued, model.EventOpened, model.EventClicked, model.EventUnsubscribed, model.EventRejected,
			model.EventSuppressed:
		}
	}
}

// Deliver runs one queue attempt for a message (the DeliveryService path of
// the nats dispatch driver). Like Dispatch it is idempotent per recipient.
// Unlike Dispatch it decides the retry itself: deferred recipients set
// Retry, and a message that can never be delivered (message, credential,
// domain or content gone or invalid; content purged by the retention job
// bounces with ContentExpiredDetail) or a final attempt that did not
// finish bounces the pending recipients and sets GaveUp. Errors are
// returned only when the queue should retry (model.ErrUnavailable and
// other infrastructure failures) and the attempt is not final.
func (d *Dispatcher) Deliver(ctx context.Context, orgID model.OrgID, id model.MessageID, attempt Attempt) (Result, error) {
	events, err := d.attempt(ctx, orgID, id)
	var result Result
	result.add(events)
	switch {
	case err == nil && !deferred(events):
		return result, nil
	case err == nil && !attempt.Final:
		result.Retry = true
		return result, nil
	case err != nil && !permanent(err) && !attempt.Final:
		return Result{}, err
	case err != nil:
		d.d.Logger.WarnContext(ctx, "delivery abandoned", "org_id", string(orgID), "message_id", string(id),
			"attempt", attempt.Number, "error", err)
	}
	n, gerr := d.giveUp(ctx, orgID, id, GiveUpDetail(err, attempt.Number))
	if gerr != nil {
		return Result{}, gerr
	}
	result.Bounced += n
	result.GaveUp = true
	return result, nil
}

// permanent reports whether an attempt error can never succeed on retry.
func permanent(err error) bool {
	if errors.Is(err, model.ErrUnavailable) {
		return false
	}
	return errors.Is(err, model.ErrNotFound) || errors.Is(err, model.ErrInvalid)
}

// giveUp bounces every recipient still pending with detail and returns how
// many.
func (d *Dispatcher) giveUp(ctx context.Context, orgID model.OrgID, id model.MessageID, detail string) (int, error) {
	m, err := d.d.Messages.GetMessage(ctx, orgID, id)
	if errors.Is(err, model.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("delivery: give up: load message: %w", err)
	}
	events, err := AbandonedEvents(&m, d.d.IDs, d.d.Clock.Now(), detail)
	if err != nil {
		return 0, fmt.Errorf("delivery: give up: %w", err)
	}
	if len(events) == 0 {
		return 0, nil
	}
	if err := d.d.Messages.AppendEvents(ctx, orgID, events); err != nil {
		return 0, fmt.Errorf("delivery: give up: append events: %w", err)
	}
	return len(events), nil
}
