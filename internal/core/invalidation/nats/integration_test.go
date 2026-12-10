//go:build integration

package nats_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// natsImage is the NATS server image of the local stack (deploy/compose).
const natsImage = "nats:2.15-alpine"

// TestRevokeOnOneReplicaEvictsOnTheOtherThroughNATS runs the two-replica
// revocation scenario against the production server image.
func TestRevokeOnOneReplicaEvictsOnTheOtherThroughNATS(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        natsImage,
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
	requireRevocationReachesTheOtherReplica(t, fmt.Sprintf("nats://%s:%s", host, port.Port()))
}
