package nats_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credential"
	"github.com/meghrazchi/concord/internal/core/idgen"
	invnats "github.com/meghrazchi/concord/internal/core/invalidation/nats"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/mailq/natstest"
)

// TestRevokeOnOneReplicaEvictsOnTheOtherEmbeddedServer is the two-replica
// scenario against an embedded NATS server (the integration test runs the
// same one against the production server image).
func TestRevokeOnOneReplicaEvictsOnTheOtherEmbeddedServer(t *testing.T) {
	t.Parallel()
	requireRevocationReachesTheOtherReplica(t, natstest.Start(t).ClientURL())
}

// requireRevocationReachesTheOtherReplica runs two Mail Core credential
// services as two replicas (own NATS connection each, one shared store)
// against the NATS server at url. The clock never advances, so the cache TTL
// cannot be what ends B's cached authentication: only the invalidation
// published by A can.
func requireRevocationReachesTheOtherReplica(t *testing.T, url string) {
	t.Helper()
	ctx := t.Context()
	store := memory.New()
	clk := clock.NewManual(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	ids := idgen.New(clk)
	replica := func() *credential.Service {
		conn, err := natsgo.Connect(url)
		require.NoError(t, err)
		t.Cleanup(conn.Close)
		bus, err := invnats.New(conn, invnats.Config{})
		require.NoError(t, err)
		reader := sdkmetric.NewManualReader()
		meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
		svc, err := credential.New(credential.Deps{
			Credentials: store.Stores().Credentials, Organizations: store.Stores().Organizations, Domains: store.Stores().Domains, Idempotency: store.Stores().Idempotency,
			Tx: store, IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk), Logger: slog.New(slog.DiscardHandler),
			Config: credential.Config{Argon2: credential.Params{Memory: 64, Time: 1, Threads: 1}}, Invalidations: bus, Meter: meter,
		})
		require.NoError(t, err)
		runCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
		done := make(chan error, 1)
		go func() { done <- svc.RunInvalidation(runCtx) }()
		t.Cleanup(func() {
			stop()
			require.NoError(t, <-done)
		})
		// Revoking before the subscription is live would test nothing: the
		// published invalidation would have no subscriber.
		require.Eventually(t, func() bool { return subscribed(ctx, t, reader) }, 30*time.Second, 10*time.Millisecond)
		return svc
	}
	replicaA, replicaB := replica(), replica()

	orgID := model.NewOrgID(mustUUID(t, ids))
	require.NoError(t, store.Stores().Organizations.CreateOrganization(ctx, model.Organization{
		ID: orgID, Slug: "acme", Name: "acme", TrustTier: model.TrustProbation, CreatedAt: clk.Now(),
	}))
	var admin, victim credential.Created
	require.NoError(t, store.InTenantTx(ctx, orgID, func(ctx context.Context, tx ports.Stores) error {
		for _, target := range []struct {
			out    *credential.Created
			scopes []model.Scope
		}{{&admin, model.AllScopes()}, {&victim, []model.Scope{model.ScopeSendTx}}} {
			cred, key, err := replicaA.Issue(ctx, tx, orgID, credential.IssueInput{Name: "key", Kind: model.CredentialLive, Scopes: target.scopes})
			if err != nil {
				return err
			}
			*target.out = credential.Created{Credential: cred, Secret: key.Reveal()}
		}
		return nil
	}))

	// Both replicas cache the key.
	_, err := replicaB.Authenticate(ctx, victim.Secret)
	require.NoError(t, err)
	_, err = replicaA.Authenticate(ctx, victim.Secret)
	require.NoError(t, err)

	_, err = replicaA.Revoke(ctx, admin.Credential.Principal(), string(victim.Credential.ID), "")
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		_, err := replicaB.Authenticate(ctx, victim.Secret)
		return err != nil
	}, 10*time.Second, 10*time.Millisecond, "replica B must stop accepting the revoked key without waiting for the cache TTL")
	_, err = replicaB.Authenticate(ctx, victim.Secret)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = replicaB.Authenticate(ctx, admin.Secret)
	require.NoError(t, err, "other keys are unaffected")
}

func mustUUID(t *testing.T, ids *idgen.Generator) model.UUID {
	t.Helper()
	u, err := ids.NewUUID()
	require.NoError(t, err)
	return u
}

// subscribed reports whether the subscribed gauge of a replica is 1.
func subscribed(ctx context.Context, t *testing.T, reader *sdkmetric.ManualReader) bool {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if gauge, ok := m.Data.(metricdata.Gauge[int64]); ok && m.Name == "concord_credential_invalidation_subscribed" {
				return len(gauge.DataPoints) == 1 && gauge.DataPoints[0].Value == 1
			}
		}
	}
	return false
}
