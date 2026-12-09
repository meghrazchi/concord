package nats_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dispatchnats "github.com/meghrazchi/concord/internal/core/dispatch/nats"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/mailq"
	"github.com/meghrazchi/concord/internal/platform/mailq/natstest"
)

const (
	orgID model.OrgID     = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	msgID model.MessageID = "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
)

var streams = mailq.StreamConfig{Replicas: 1, Storage: mailq.StorageMemory}

func newDispatcher(t *testing.T, nc *natsgo.Conn) *dispatchnats.Dispatcher {
	t.Helper()
	d, err := dispatchnats.New(nc, dispatchnats.Config{Streams: streams}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	return d
}

func TestNewValidates(t *testing.T) {
	t.Parallel()
	nc := natstest.Connect(t, natstest.Start(t))
	log := slog.New(slog.DiscardHandler)
	_, err := dispatchnats.New(nil, dispatchnats.Config{Streams: streams}, log)
	require.Error(t, err)
	_, err = dispatchnats.New(nc, dispatchnats.Config{Streams: streams}, nil)
	require.Error(t, err)
	_, err = dispatchnats.New(nc, dispatchnats.Config{Streams: mailq.StreamConfig{Replicas: 2, Storage: "file"}}, log)
	require.Error(t, err)
}

func TestDispatchPublishesAndDeduplicates(t *testing.T) {
	t.Parallel()
	conn := natstest.Connect(t, natstest.Start(t))
	dispatcher := newDispatcher(t, conn)
	ctx := t.Context()
	require.NoError(t, dispatcher.Run(ctx))
	assert.True(t, dispatcher.Provisioned())
	require.NoError(t, dispatcher.Ready(ctx))

	require.NoError(t, dispatcher.Dispatch(ctx, orgID, msgID, model.StreamTransactional))
	require.NoError(t, dispatcher.Dispatch(ctx, orgID, msgID, model.StreamTransactional), "a replay is acknowledged as a duplicate")
	require.NoError(t, dispatcher.Dispatch(ctx, orgID, "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2B", model.StreamMarketing))

	jetStream, err := jetstream.New(conn)
	require.NoError(t, err)
	tx, err := jetStream.Stream(ctx, mailq.StreamTx)
	require.NoError(t, err)
	info, err := tx.Info(ctx)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), info.State.Msgs, "the duplicate window drops the replay")

	raw, err := tx.GetMsg(ctx, info.State.FirstSeq)
	require.NoError(t, err)
	assert.Equal(t, "tx.instant."+string(orgID), raw.Subject)
	assert.Equal(t, string(msgID), raw.Header.Get(jetstream.MsgIDHeader))
	env, err := mailq.Unmarshal(raw.Data)
	require.NoError(t, err)
	assert.Equal(t, mailq.Envelope{OrgID: string(orgID), MessageID: string(msgID), Lane: mailq.LaneTx}, env)

	mkt, err := jetStream.Stream(ctx, mailq.StreamMkt)
	require.NoError(t, err)
	info, err = mkt.Info(ctx, jetstream.WithSubjectFilter("mkt.batch.*.*"))
	require.NoError(t, err)
	assert.Equal(t, map[string]uint64{"mkt.batch." + string(orgID) + ".none": 1}, info.State.Subjects)

	require.NoError(t, dispatcher.Close(ctx))
	require.Error(t, dispatcher.Ready(ctx))
}

func TestDispatchErrors(t *testing.T) {
	t.Parallel()
	nc := natstest.Connect(t, natstest.Start(t))
	d := newDispatcher(t, nc)
	ctx := t.Context()

	err := d.Dispatch(ctx, orgID, msgID, model.StreamAll)
	require.ErrorIs(t, err, model.ErrInvalid, "no stream")
	err = d.Dispatch(ctx, "org.bad", msgID, model.StreamTransactional)
	require.ErrorIs(t, err, model.ErrInvalid)

	// Streams not provisioned: the publish is not acknowledged.
	err = d.Dispatch(ctx, orgID, msgID, model.StreamTransactional)
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestDispatchServerDown(t *testing.T) {
	t.Parallel()
	s := natstest.Start(t)
	nc := natstest.Connect(t, s)
	d, err := dispatchnats.New(nc, dispatchnats.Config{Streams: streams, PublishTimeout: 200 * time.Millisecond}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.NoError(t, d.Provision(t.Context()))
	s.Shutdown()
	err = d.Dispatch(t.Context(), orgID, msgID, model.StreamTransactional)
	require.ErrorIs(t, err, model.ErrUnavailable, "the outbox keeps the entry")
}

func TestRunMismatchAndCancel(t *testing.T) {
	t.Parallel()
	nc := natstest.Connect(t, natstest.Start(t))
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	// A pre-existing CONCORD_TX with Limits retention cannot be fixed in place.
	_, err = js.CreateStream(t.Context(), jetstream.StreamConfig{Name: mailq.StreamTx, Subjects: []string{"tx.instant.*"}, Storage: jetstream.MemoryStorage})
	require.NoError(t, err)
	d := newDispatcher(t, nc)
	require.ErrorIs(t, d.Run(t.Context()), mailq.ErrStreamMismatch)
	assert.False(t, d.Provisioned())

	// Unreachable server: Run retries until its context ends.
	s2 := natstest.Start(t)
	nc2 := natstest.Connect(t, s2)
	d2 := newDispatcher(t, nc2)
	s2.Shutdown()
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	require.NoError(t, d2.Run(ctx))
	assert.False(t, d2.Provisioned())
}
