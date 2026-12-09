package rpc_test

import (
	"crypto/rand"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// meterMessage stores a message of org created at at with n accepted
// recipients and meters it.
func (s *identStack) meterMessage(org model.OrgID, meteredAt time.Time, stream model.Stream, n int) {
	s.t.Helper()
	ctx := s.t.Context()
	stores := s.store.Stores()
	id := model.NewMessageID(identUUID(s.t, meteredAt))
	require.NoError(s.t, stores.Messages.CreateMessage(ctx, org, model.Message{
		ID: id, OrgID: org, Stream: stream, From: "a@acme.test", SizeBytes: 100, CreatedAt: meteredAt,
	}))
	events := make([]model.Event, n)
	for i := range events {
		events[i] = model.Event{
			ID: model.NewEventID(identUUID(s.t, meteredAt)), OrgID: org, MessageID: id, Type: model.EventQueued,
			Recipient: "r@example.org", OccurredAt: meteredAt,
		}
	}
	require.NoError(s.t, stores.Messages.AppendEvents(ctx, org, events))
	_, err := stores.Usage.MeterUsage(ctx, meteredAt, 1000)
	require.NoError(s.t, err)
}

func TestUsageRoundTrip(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	ctx := t.Context()
	today := model.UTCDay(identEpoch)
	stack.meterMessage(stack.orgA, today.Add(time.Hour), model.StreamTransactional, 3)
	stack.meterMessage(stack.orgA, today.Add(-24*time.Hour), model.StreamMarketing, 2)
	stack.meterMessage(stack.orgB, today, model.StreamTransactional, 9)

	res, err := stack.usage.GetUsage(ctx, identAuthed(stack.adminA, &corev1.GetUsageRequest{}))
	require.NoError(t, err)
	m := res.Msg
	assert.Equal(t, today.Format(time.DateOnly), m.GetEndDate())
	assert.Equal(t, today.AddDate(0, 0, -29).Format(time.DateOnly), m.GetStartDate())
	require.Len(t, m.GetDays(), 2)
	assert.Equal(t, today.AddDate(0, 0, -1).Format(time.DateOnly), m.GetDays()[0].GetDate())
	assert.Equal(t, corev1.Stream_STREAM_MARKETING, m.GetDays()[0].GetStream())
	assert.Equal(t, int64(2), m.GetDays()[0].GetCounters().GetAccepted())
	assert.Equal(t, int64(5), m.GetTotals().GetAccepted(), "org B's usage is not included")
	assert.Equal(t, int64(2), m.GetTotals().GetMessages())
	assert.Equal(t, int64(200), m.GetTotals().GetSizeBytes())

	res, err = stack.usage.GetUsage(ctx, identAuthed(stack.adminA, &corev1.GetUsageRequest{
		StartDate: today.Format(time.DateOnly), EndDate: today.Format(time.DateOnly),
		Stream: corev1.Stream_STREAM_TRANSACTIONAL,
	}))
	require.NoError(t, err)
	require.Len(t, res.Msg.GetDays(), 1)
	assert.Equal(t, int64(3), res.Msg.GetTotals().GetAccepted())

	_, err = stack.usage.GetUsage(ctx, identAuthed(stack.adminA, &corev1.GetUsageRequest{StartDate: "2020-01-01", EndDate: "2026-01-01"}))
	identRequireReason(t, err, reason.InvalidArgument)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = stack.usage.GetUsage(ctx, identAuthed(stack.adminA, &corev1.GetUsageRequest{EndDate: "yesterday"}))
	identRequireReason(t, err, reason.InvalidArgument)
	_, err = stack.usage.GetUsage(ctx, identAuthed(stack.adminA, &corev1.GetUsageRequest{Stream: corev1.Stream(9)}))
	identRequireReason(t, err, reason.InvalidArgument)
}

func identUUID(t *testing.T, at time.Time) model.UUID {
	t.Helper()
	u, err := model.NewUUIDv7(at, rand.Reader)
	require.NoError(t, err)
	return u
}
