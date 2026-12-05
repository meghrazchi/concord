package delivery_test

import (
	"context"
	"errors"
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
	f := newFixture(t, true)
	f.message(t, liveCred, "ana@example.org", "bounce@example.org", "later@example.org")
	d := f.dispatcher(t)

	r, err := d.Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 1})
	require.NoError(t, err)
	assert.Equal(t, delivery.Result{Sent: 1, Bounced: 1, Deferred: 1, Retry: true}, r)

	// The final attempt bounces the recipient that is still deferred.
	f.clock.Advance(time.Minute)
	r, err = d.Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 8, Final: true})
	require.NoError(t, err)
	assert.Equal(t, delivery.Result{Deferred: 1, Bounced: 1, GaveUp: true}, r)
	assert.Equal(t, model.RecipientBounced, f.statuses(t)["later@example.org"])
	assert.Equal(t, []string{"later@example.org"}, f.transport.calls[1].To, "only pending recipients are attempted")

	// A redelivered entry of a finished message sends nothing.
	r, err = d.Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 9})
	require.NoError(t, err)
	assert.Equal(t, delivery.Result{}, r)
	assert.Len(t, f.transport.calls, 2)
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
	f := newFixture(t, true)
	f.message(t, liveCred, "ana@example.org")
	f.transport.err = errors.Join(model.ErrUnavailable, errors.New("relay down"))
	d := f.dispatcher(t)

	_, err := d.Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 1})
	require.ErrorIs(t, err, model.ErrUnavailable, "not final: the queue retries")
	assert.Equal(t, model.RecipientQueued, f.statuses(t)["ana@example.org"])

	r, err := d.Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 8, Final: true})
	require.NoError(t, err)
	assert.Equal(t, delivery.Result{Bounced: 1, GaveUp: true}, r)
	assert.Equal(t, model.RecipientBounced, f.statuses(t)["ana@example.org"])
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
