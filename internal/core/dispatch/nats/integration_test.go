//go:build integration

package nats_test

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	dispatchnats "github.com/meghrazchi/concord/internal/core/dispatch/nats"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/mailq"
)

// natsImage is the NATS server image of the local stack (deploy/compose).
const natsImage = "nats:2.15-alpine"

// TestDispatchAgainstNATSContainer provisions file-backed streams on the
// production server image and checks publish acknowledgement and Msg-Id
// de-duplication end to end.
func TestDispatchAgainstNATSContainer(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        natsImage,
			Cmd:          []string{"--jetstream", "--store_dir", "/data"},
			ExposedPorts: []string{"4222/tcp"},
			WaitingFor:   wait.ForLog("Server is ready"),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = container.Terminate(context.WithoutCancel(ctx)) })
	host, err := container.Host(ctx)
	require.NoError(t, err)
	port, err := container.MappedPort(ctx, "4222/tcp")
	require.NoError(t, err)

	conn, err := natsgo.Connect(fmt.Sprintf("nats://%s:%s", host, port.Port()))
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	d, err := dispatchnats.New(conn, dispatchnats.Config{Streams: mailq.StreamConfig{Replicas: 1, Storage: mailq.StorageFile}},
		slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.NoError(t, d.Run(ctx))

	for range 2 {
		require.NoError(t, d.Dispatch(ctx, orgID, msgID, model.StreamMarketing))
	}
	js, err := jetstream.New(conn)
	require.NoError(t, err)
	s, err := js.Stream(ctx, mailq.StreamMkt)
	require.NoError(t, err)
	info, err := s.Info(ctx)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), info.State.Msgs)
	assert.Equal(t, jetstream.WorkQueuePolicy, info.Config.Retention)
}
