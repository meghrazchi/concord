package delivery_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/delivery"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func TestDeliverCountsAndRetries(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, true)
	fixture.message(t, liveCred, "ana@example.org", "bounce@example.org", "later@example.org")
	dispatcher := fixture.dispatcher(t)

	result, err := dispatcher.Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 1})
	require.NoError(t, err)
	assert.Equal(t, delivery.Result{Sent: 1, Bounced: 1, Deferred: 1, Retry: true}, result)

	// The final attempt bounces the recipient that is still deferred.
	fixture.clock.Advance(time.Minute)
	result, err = dispatcher.Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 8, Final: true})
	require.NoError(t, err)
	assert.Equal(t, delivery.Result{Deferred: 1, Bounced: 1, GaveUp: true}, result)
	assert.Equal(t, model.RecipientBounced, fixture.statuses(t)["later@example.org"])
	assert.Equal(t, []string{"later@example.org"}, fixture.transport.calls[1].To, "only pending recipients are attempted")

	// A redelivered entry of a finished message sends nothing.
	result, err = dispatcher.Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 9})
	require.NoError(t, err)
	assert.Equal(t, delivery.Result{}, result)
	assert.Len(t, fixture.transport.calls, 2)
}

func TestDeliverSandboxOutcomes(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	f.message(t, testCred, "ana@example.org", "complaint@sandbox.concord.dev", "defer@sandbox.concord.dev")
	r, err := f.dispatcher(t).Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 1})
	require.NoError(t, err)
	assert.Equal(t, delivery.Result{Delivered: 3, Complained: 1, Deferred: 1}, r, "the sandbox defer is followed by a delivery")
}

func TestDeliverRetryableErrors(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, true)
	fixture.message(t, liveCred, "ana@example.org")
	fixture.transport.err = errors.Join(model.ErrUnavailable, errors.New("relay down"))
	d := fixture.dispatcher(t)

	_, err := d.Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 1})
	require.ErrorIs(t, err, model.ErrUnavailable, "not final: the queue retries")
	assert.Equal(t, model.RecipientQueued, fixture.statuses(t)["ana@example.org"])

	r, err := d.Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 8, Final: true})
	require.NoError(t, err)
	assert.Equal(t, delivery.Result{Bounced: 1, GaveUp: true}, r)
	assert.Equal(t, model.RecipientBounced, fixture.statuses(t)["ana@example.org"])
}

func TestDeliverPermanentErrorsGiveUp(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	d := f.dispatcher(t)

	// The message is gone: nothing to bounce.
	r, err := d.Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 1})
	require.NoError(t, err)
	assert.Equal(t, delivery.Result{GaveUp: true}, r)

	// The content is gone: the pending recipients are bounced at once.
	f.message(t, liveCred, "ana@example.org")
	require.NoError(t, f.blobs.Delete(t.Context(), orgID, "mime/"+string(msgID)+".eml"))
	r, err = d.Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 1})
	require.NoError(t, err)
	assert.Equal(t, delivery.Result{Bounced: 1, GaveUp: true}, r)
}

// flakyStore fails GetMessage after failAfter successful calls.
type flakyStore struct {
	ports.MessageStore
	calls, failAfter int
}

func (s *flakyStore) GetMessage(ctx context.Context, orgID model.OrgID, id model.MessageID) (model.Message, error) {
	s.calls++
	if s.calls > s.failAfter {
		return model.Message{}, model.ErrUnavailable
	}
	return s.MessageStore.GetMessage(ctx, orgID, id)
}

func TestDeliverGiveUpFailure(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	f.message(t, liveCred, "ana@example.org")
	f.transport.err = model.ErrUnavailable
	f.deps.Messages = &flakyStore{MessageStore: f.store, failAfter: 1}
	d := f.dispatcher(t)
	_, err := d.Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 8, Final: true})
	require.ErrorIs(t, err, model.ErrUnavailable, "the store failed while giving up")
}

// ctxCheckingStore fails AppendEvents on a done context, as a database
// driver does.
type ctxCheckingStore struct {
	ports.MessageStore
}

func (s ctxCheckingStore) AppendEvents(ctx context.Context, orgID model.OrgID, events []model.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.MessageStore.AppendEvents(ctx, orgID, events)
}

// TestDeliverRecordsAfterCallerGaveUp is the regression for a relay that
// accepted the message just as the caller's deadline ended: the outcome
// must still be recorded, or the next attempt sends it again. The
// transport also stops before the caller's deadline to leave time for it.
func TestDeliverRecordsAfterCallerGaveUp(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, true)
	fixture.message(t, liveCred, "ana@example.org")
	fixture.deps.Messages = ctxCheckingStore{fixture.store}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	callerDeadline, _ := ctx.Deadline()
	var sendDeadline time.Time
	fixture.transport.onSend = func(sctx context.Context) {
		sendDeadline, _ = sctx.Deadline()
		cancel() // the caller gives up while the relay answers
	}
	r, err := fixture.dispatcher(t).Deliver(ctx, orgID, msgID, delivery.Attempt{Number: 1})
	require.NoError(t, err)
	assert.Equal(t, 1, r.Sent)
	assert.Equal(t, model.RecipientSent, fixture.statuses(t)["ana@example.org"], "the send was recorded")
	assert.WithinDuration(t, callerDeadline.Add(-10*time.Second), sendDeadline, time.Second,
		"the transport ends before the caller's deadline")

	// Another attempt sends nothing.
	_, err = fixture.dispatcher(t).Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 2})
	require.NoError(t, err)
	assert.Len(t, fixture.transport.calls, 1)
}

// TestDeliverBouncesWhenContentExpired checks that a message whose content
// was purged by the retention job (or is gone from the blob store) is
// bounced at once with a clear detail instead of being retried.
func TestDeliverBouncesWhenContentExpired(t *testing.T) {
	t.Parallel()
	for name, expire := range map[string]func(t *testing.T, f *fixture){
		"purged": func(t *testing.T, f *fixture) {
			t.Helper()
			key := "mime/" + string(msgID) + ".eml"
			require.NoError(t, f.blobs.Delete(t.Context(), orgID, key))
			require.NoError(t, f.store.MarkBodyPurged(t.Context(), orgID, msgID, key, startTime))
		},
		"deleted before marking": func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, f.blobs.Delete(t.Context(), orgID, "mime/"+string(msgID)+".eml"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newFixture(t, true)
			fixture.message(t, liveCred, "ana@example.org", "bob@example.org")
			expire(t, fixture)
			d := fixture.dispatcher(t)
			require.ErrorIs(t, d.Dispatch(t.Context(), orgID, msgID, model.StreamTransactional), delivery.ErrContentExpired)

			r, err := d.Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 1})
			require.NoError(t, err)
			assert.Equal(t, delivery.Result{Bounced: 2, GaveUp: true}, r, "not retried")
			assert.Equal(t, map[string]model.RecipientStatus{
				"ana@example.org": model.RecipientBounced, "bob@example.org": model.RecipientBounced,
			}, fixture.statuses(t))
			events := fixture.events(t)
			require.Len(t, events, 2)
			for _, e := range events {
				assert.Equal(t, model.EventBounced, e.Type)
				assert.Equal(t, delivery.ContentExpiredDetail, e.Detail)
			}
			assert.Empty(t, fixture.transport.calls, "nothing was sent")
		})
	}
}

func TestGiveUpDetail(t *testing.T) {
	t.Parallel()
	assert.Equal(t, delivery.ContentExpiredDetail, delivery.GiveUpDetail(fmt.Errorf("x: %w", delivery.ErrContentExpired), 3))
	assert.Equal(t, "delivery retries exhausted after 3 attempts", delivery.GiveUpDetail(delivery.ErrDeferred, 3))
	assert.Equal(t, "delivery retries exhausted after 1 attempts", delivery.GiveUpDetail(nil, 1))
	require.ErrorIs(t, delivery.ErrContentExpired, model.ErrNotFound, "content expiry is permanent")
}
