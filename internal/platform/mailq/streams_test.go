package mailq_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/mailq"
	"github.com/meghrazchi/concord/internal/platform/mailq/natstest"
)

func TestStreamConfigValidate(t *testing.T) {
	t.Parallel()
	ok := mailq.StreamConfig{Replicas: 1, Storage: mailq.StorageFile}
	require.NoError(t, ok.Validate())
	for name, c := range map[string]mailq.StreamConfig{
		"replicas":  {Replicas: 2, Storage: mailq.StorageFile},
		"storage":   {Replicas: 1, Storage: "disk"},
		"negative":  {Replicas: 1, Storage: mailq.StorageFile, TxMaxAge: -time.Second},
		"dup > age": {Replicas: 1, Storage: mailq.StorageFile, DuplicateWindow: time.Hour, TxMaxAge: time.Minute},
	} {
		assert.Error(t, c.Validate(), name)
	}
}

func TestStreamsShape(t *testing.T) {
	t.Parallel()
	streams := mailq.StreamConfig{Replicas: 3, Storage: mailq.StorageMemory, MaxBytes: 1 << 20}.Streams()
	require.Len(t, streams, 3)
	for _, s := range streams[:2] {
		assert.Equal(t, jetstream.WorkQueuePolicy, s.Retention, s.Name)
		assert.Equal(t, jetstream.DiscardNew, s.Discard, s.Name)
		assert.Equal(t, mailq.DefaultDuplicateWindow, s.Duplicates, s.Name)
	}
	assert.Equal(t, mailq.DefaultTxMaxAge, streams[0].MaxAge)
	assert.Equal(t, mailq.DefaultMktMaxAge, streams[1].MaxAge)
	assert.Equal(t, jetstream.LimitsPolicy, streams[2].Retention)
	assert.Equal(t, jetstream.MemoryStorage, streams[0].Storage)
	assert.Equal(t, 3, streams[0].Replicas)
	assert.Equal(t, int64(-1), mailq.StreamConfig{Replicas: 1, Storage: mailq.StorageFile}.Streams()[0].MaxBytes)
}

func TestProvision(t *testing.T) {
	t.Parallel()
	nc := natstest.Connect(t, natstest.Start(t))
	jetStream, err := jetstream.New(nc)
	require.NoError(t, err)
	ctx := t.Context()
	cfg := mailq.StreamConfig{Replicas: 1, Storage: mailq.StorageFile}

	require.NoError(t, mailq.Provision(ctx, jetStream, cfg))
	require.NoError(t, mailq.Provision(ctx, jetStream, cfg), "idempotent")
	for _, name := range []string{mailq.StreamTx, mailq.StreamMkt, mailq.StreamDLQ} {
		_, err := jetStream.Stream(ctx, name)
		require.NoError(t, err, name)
	}

	// Limits are updated in place.
	cfg.TxMaxAge = time.Hour
	require.NoError(t, mailq.Provision(ctx, jetStream, cfg))
	s, err := jetStream.Stream(ctx, mailq.StreamTx)
	require.NoError(t, err)
	assert.Equal(t, time.Hour, s.CachedInfo().Config.MaxAge)

	// Retention and storage cannot change in place.
	cfg.Storage = mailq.StorageMemory
	require.ErrorIs(t, mailq.Provision(ctx, jetStream, cfg), mailq.ErrStreamMismatch)
}

// failingJS fails each call of the provisioning API on demand.
type failingJS struct {
	mailq.StreamAPI
	lookup, create, update error
}

func (f failingJS) Stream(ctx context.Context, name string) (jetstream.Stream, error) {
	if f.lookup != nil {
		return nil, f.lookup
	}
	return f.StreamAPI.Stream(ctx, name)
}

func (f failingJS) CreateStream(ctx context.Context, c jetstream.StreamConfig) (jetstream.Stream, error) {
	if f.create != nil {
		return nil, f.create
	}
	return f.StreamAPI.CreateStream(ctx, c)
}

func (f failingJS) UpdateStream(ctx context.Context, c jetstream.StreamConfig) (jetstream.Stream, error) {
	if f.update != nil {
		return nil, f.update
	}
	return f.StreamAPI.UpdateStream(ctx, c)
}

func TestProvisionErrors(t *testing.T) {
	t.Parallel()
	nc := natstest.Connect(t, natstest.Start(t))
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	boom := errors.New("boom")
	cfg := mailq.StreamConfig{Replicas: 1, Storage: mailq.StorageFile}

	require.ErrorIs(t, mailq.Provision(t.Context(), failingJS{StreamAPI: js, lookup: boom}, cfg), boom)
	require.ErrorIs(t, mailq.Provision(t.Context(), failingJS{StreamAPI: js, create: boom}, cfg), boom)
	require.NoError(t, mailq.Provision(t.Context(), js, cfg))
	cfg.MktMaxAge = time.Hour
	require.ErrorIs(t, mailq.Provision(t.Context(), failingJS{StreamAPI: js, update: boom}, cfg), boom)
}
