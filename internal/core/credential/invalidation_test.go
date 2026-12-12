package credential

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/invalidation/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// replica is a second Mail Core process over the same store and bus.
func (env *fixture) replica(bus ports.CredentialInvalidationBus, cfg Config) *Service {
	env.t.Helper()
	if cfg.Argon2 == (Params{}) {
		cfg.Argon2 = cheap
	}
	svc, err := New(Deps{
		Credentials: env.stores.Credentials, Organizations: env.stores.Organizations, Domains: env.stores.Domains, Idempotency: env.stores.Idempotency,
		Tx: env.mem, IDs: env.ids, Clock: env.clock, Audit: audit.NewRecorder(env.ids, env.clock),
		Logger: slog.New(slog.DiscardHandler), Config: cfg, Invalidations: bus,
	})
	require.NoError(env.t, err)
	svc.h = &countingHasher{hasher: svc.h}
	return svc
}

// verifies is how many Argon2 verifications a replica made.
func verifies(svc *Service) int64 { return svc.h.(*countingHasher).verifies.Load() }

// run starts svc's invalidation loop and waits until it is subscribed.
func run(t *testing.T, svc *Service) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan error, 1)
	go func() { done <- svc.RunInvalidation(ctx) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	require.Eventually(t, svc.inval.subscribed.Load, 5*time.Second, time.Millisecond)
}

// twoReplicas returns replicas A and B on one memory bus, both subscribed.
func twoReplicas(t *testing.T) (env *fixture, replicaA, replicaB *Service, bus *memory.Bus) {
	t.Helper()
	bus = memory.New()
	env = newFixture(t)
	replicaA, replicaB = env.replica(bus, Config{}), env.replica(bus, Config{})
	run(t, replicaA)
	run(t, replicaB)
	return env, replicaA, replicaB, bus
}

func TestRevokeOnOneReplicaEvictsOnTheOthers(t *testing.T) {
	t.Parallel()
	env, replicaA, replicaB, _ := twoReplicas(t)
	ctx := t.Context()
	key := env.create(env.adminA, CreateInput{Scopes: []string{"send:tx", "credential:write"}})
	for _, svc := range []*Service{replicaA, replicaB} {
		_, err := svc.Authenticate(ctx, key.Secret)
		require.NoError(t, err)
	}

	_, err := replicaA.Revoke(ctx, env.adminA, string(key.Credential.ID), "")
	require.NoError(t, err)

	for name, svc := range map[string]*Service{"revoking replica": replicaA, "other replica": replicaB} {
		_, err := svc.Authenticate(ctx, key.Secret)
		require.ErrorIs(t, err, model.ErrUnauthenticated, name)
	}
}

func TestInvalidateOrgEvictsOnlyThatOrganization(t *testing.T) {
	t.Parallel()
	env, replicaA, replicaB, _ := twoReplicas(t)
	ctx := t.Context()
	keyA := env.issue(env.orgA, model.CredentialLive, []model.Scope{model.ScopeSendTx})
	keyB := env.issue(env.orgB, model.CredentialSMTP, []model.Scope{model.ScopeSendTx})
	for _, secret := range []string{keyA.Secret, keyB.Secret} {
		_, err := replicaB.Authenticate(ctx, secret)
		require.NoError(t, err)
	}
	require.Equal(t, 2, replicaB.cache.len())

	replicaA.InvalidateOrg(ctx, env.orgA)

	assert.Equal(t, 1, replicaB.cache.len(), "only the invalidated organization's entries are dropped")
	before := verifies(replicaB)
	_, err := replicaB.Authenticate(ctx, keyB.Secret)
	require.NoError(t, err)
	assert.Equal(t, before, verifies(replicaB), "the other organization is still served from the cache")
}

func TestInvalidateOrgOnTheSameReplicaIsSynchronous(t *testing.T) {
	t.Parallel()
	env := newFixture(t) // no bus: local only
	key := env.issue(env.orgA, model.CredentialLive, []model.Scope{model.ScopeSendTx})
	_, err := env.svc.Authenticate(t.Context(), key.Secret)
	require.NoError(t, err)
	require.Equal(t, 1, env.svc.cache.len())

	env.svc.InvalidateOrg(t.Context(), env.orgA)
	assert.Zero(t, env.svc.cache.len())
	env.svc.InvalidateCredential(t.Context(), env.orgA, key.Credential.ID)
}

func TestInvalidationRacingALoadIsNotCached(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	c := newCache(time.Minute, time.Second, 10)
	k := env.svc.cacheKey("secret")
	gen := c.generation()
	c.invalidateOrg(env.orgA)
	c.put(k, model.Principal{OrgID: env.orgA, CredentialID: "key_x"}, epoch, gen)
	assert.Zero(t, c.len(), "an entry loaded before an org invalidation is refused")

	gen = c.generation()
	c.clear()
	c.put(k, model.Principal{OrgID: env.orgA, CredentialID: "key_x"}, epoch, gen)
	assert.Zero(t, c.len(), "an entry loaded before a full clear is refused")
}

func TestUnsubscribedReplicaServesTheCacheOnlyBriefly(t *testing.T) {
	t.Parallel()
	bus := memory.New()
	env := newFixture(t)
	svc := env.replica(bus, Config{}) // never run: no subscription yet
	key := env.issue(env.orgA, model.CredentialLive, []model.Scope{model.ScopeSendTx})
	ctx := t.Context()

	_, err := svc.Authenticate(ctx, key.Secret)
	require.NoError(t, err)
	before := verifies(svc)
	_, err = svc.Authenticate(ctx, key.Secret)
	require.NoError(t, err)
	assert.Equal(t, before, verifies(svc), "a fresh entry is served while degraded")

	_, err = env.stores.Credentials.RevokeCredential(ctx, env.orgA, key.Credential.ID, env.clock.Now())
	require.NoError(t, err)
	env.clock.Advance(DefaultDegradedTTL)
	_, err = svc.Authenticate(ctx, key.Secret)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "without a subscription a revocation is seen after the degraded TTL, not the full one")
	assert.Less(t, DefaultDegradedTTL, DefaultCacheTTL)
}

func TestNegativeDegradedTTLServesNothingFromTheCache(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	svc := env.replica(memory.New(), Config{DegradedCacheTTL: -1}) // not subscribed: degraded
	key := env.issue(env.orgA, model.CredentialLive, []model.Scope{model.ScopeSendTx})
	for i := range int64(3) {
		_, err := svc.Authenticate(t.Context(), key.Secret)
		require.NoError(t, err)
		assert.Equal(t, i+1, verifies(svc), "every call verifies again")
	}
}

func TestBusOutageDegradesAndRecoveryDropsTheCache(t *testing.T) {
	t.Parallel()
	env, _, replicaB, bus := twoReplicas(t)
	ctx := t.Context()
	key := env.issue(env.orgA, model.CredentialLive, []model.Scope{model.ScopeSendTx})
	_, err := replicaB.Authenticate(ctx, key.Secret)
	require.NoError(t, err)

	bus.SetDown(true)
	assert.False(t, replicaB.inval.subscribed.Load())
	// Revoked while B could not hear about it.
	_, err = env.stores.Credentials.RevokeCredential(ctx, env.orgA, key.Credential.ID, env.clock.Now())
	require.NoError(t, err)
	env.clock.Advance(DefaultDegradedTTL)
	_, err = replicaB.Authenticate(ctx, key.Secret)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "degraded: the entry is no longer served after the short TTL")

	other := env.issue(env.orgA, model.CredentialLive, []model.Scope{model.ScopeSendTx})
	_, err = replicaB.Authenticate(ctx, other.Secret)
	require.NoError(t, err)
	require.Equal(t, 1, replicaB.cache.len())
	bus.SetDown(false)
	assert.True(t, replicaB.inval.subscribed.Load())
	assert.Zero(t, replicaB.cache.len(), "the subscription is back: messages may have been missed, so the cache is dropped")
}

func TestRevokeSucceedsWhenThePublishFails(t *testing.T) {
	t.Parallel()
	env, replicaA, _, bus := twoReplicas(t)
	ctx := t.Context()
	key := env.create(env.adminA, CreateInput{Scopes: []string{"send:tx", "credential:write"}})
	_, err := replicaA.Authenticate(ctx, key.Secret)
	require.NoError(t, err)

	bus.SetDown(true)
	_, err = replicaA.Revoke(ctx, env.adminA, string(key.Credential.ID), "")
	require.NoError(t, err, "the revocation committed; the failed publish is only logged")
	_, err = replicaA.Authenticate(ctx, key.Secret)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "the local cache was invalidated anyway")
}

func TestMalformedInvalidationIsIgnored(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	key := env.issue(env.orgA, model.CredentialLive, []model.Scope{model.ScopeSendTx})
	_, err := env.svc.Authenticate(t.Context(), key.Secret)
	require.NoError(t, err)

	for _, bad := range []model.CredentialInvalidation{
		{},
		{OrgID: "not-an-org"},
		{OrgID: env.orgA, CredentialID: "not-a-credential"},
	} {
		env.svc.applyInvalidation(bad)
	}
	assert.Equal(t, 1, env.svc.cache.len(), "a malformed message evicts nothing")
}

func TestRunInvalidationWithoutBusReturns(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	require.NoError(t, env.svc.RunInvalidation(t.Context()))
}

func TestRunInvalidationRetriesUntilTheBusIsBack(t *testing.T) {
	t.Parallel()
	bus := memory.New()
	bus.SetDown(true)
	env := newFixture(t)
	svc := env.replica(bus, Config{})
	svc.inval.resubMin, svc.inval.resubMax = time.Millisecond, 4*time.Millisecond

	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan error, 1)
	go func() { done <- svc.RunInvalidation(ctx) }()
	time.Sleep(20 * time.Millisecond) // several failed attempts
	assert.False(t, svc.inval.subscribed.Load())

	bus.SetDown(false)
	require.Eventually(t, svc.inval.subscribed.Load, 5*time.Second, time.Millisecond)
	cancel()
	require.NoError(t, <-done)
	assert.False(t, svc.inval.subscribed.Load(), "stopped: not subscribed")
}

func TestRunInvalidationStopsWhileRetrying(t *testing.T) {
	t.Parallel()
	bus := memory.New()
	bus.SetDown(true)
	env := newFixture(t)
	svc := env.replica(bus, Config{})
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan error, 1)
	go func() { done <- svc.RunInvalidation(ctx) }()
	cancel()
	require.NoError(t, <-done)
}

type failingCloser struct{}

func (failingCloser) Close() error { return errors.New("close failed") }

// closeFailBus subscribes fine but fails to close.
type closeFailBus struct{ memory.Bus }

func (*closeFailBus) Subscribe(_ context.Context, _ func(model.CredentialInvalidation), onHealth func(bool)) (io.Closer, error) {
	onHealth(true)
	return failingCloser{}, nil
}

func TestRunInvalidationReportsACloseFailure(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	svc := env.replica(&closeFailBus{}, Config{})
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan error, 1)
	go func() { done <- svc.RunInvalidation(ctx) }()
	require.Eventually(t, svc.inval.subscribed.Load, 5*time.Second, time.Millisecond)
	cancel()
	require.ErrorContains(t, <-done, "close failed")
}

func TestCacheKeyIsKeyedNotAPlainDigest(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	other := env.replica(nil, Config{})
	secret := "concord_live_abcdefghijkl_secret"
	assert.NotEqual(t, sha256.Sum256([]byte(secret)), env.svc.cacheKey(secret), "no plain digest of a secret")
	first := env.svc.cacheKey(secret)
	assert.Equal(t, first, env.svc.cacheKey(secret))
	assert.NotEqual(t, env.svc.cacheKey(secret), other.cacheKey(secret), "each process has its own key")
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("no entropy") }

func TestCacheKeyNeedsEntropy(t *testing.T) {
	t.Parallel()
	_, err := newCacheMAC(failingReader{})
	require.ErrorContains(t, err, "cache key")
}

func TestInvalidationMetrics(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	bus := memory.New()
	env := newFixture(t)
	svc, err := New(Deps{
		Credentials: env.stores.Credentials, Organizations: env.stores.Organizations, Domains: env.stores.Domains, Idempotency: env.stores.Idempotency,
		Tx: env.mem, IDs: env.ids, Clock: env.clock, Audit: audit.NewRecorder(env.ids, env.clock),
		Logger: slog.New(slog.DiscardHandler), Config: Config{Argon2: cheap}, Invalidations: bus, Meter: meter,
	})
	require.NoError(t, err)

	gauge := func() int64 { return collect(t, reader)["concord_credential_invalidation_subscribed"] }
	assert.Equal(t, int64(0), gauge(), "not subscribed before the loop runs")
	run(t, svc)
	assert.Equal(t, int64(1), gauge())

	key := env.issue(env.orgA, model.CredentialLive, []model.Scope{model.ScopeSendTx})
	_, err = svc.Authenticate(t.Context(), key.Secret)
	require.NoError(t, err)
	svc.InvalidateCredential(t.Context(), env.orgA, key.Credential.ID)
	svc.applyInvalidation(model.CredentialInvalidation{})
	bus.SetDown(true)
	assert.Equal(t, int64(0), gauge(), "unsubscribed after the outage")
	svc.InvalidateOrg(t.Context(), env.orgA) // publish fails

	got := collect(t, reader)
	assert.Equal(t, int64(2), got["concord_credential_invalidations_published_total"], "one ok, one error")
	assert.Equal(t, int64(2), got["concord_credential_invalidations_received_total"], "the own message and the malformed one")
	assert.Equal(t, int64(0), got["concord_credential_invalidations_applied_total"], "the own message found the entry already evicted")
	assert.GreaterOrEqual(t, got["concord_credential_invalidation_resyncs_total"], int64(1))
}

// collect sums every int64 metric by name.
func collect(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range data.DataPoints {
					out[m.Name] += p.Value
				}
			case metricdata.Gauge[int64]:
				for _, p := range data.DataPoints {
					out[m.Name] += p.Value
				}
			}
		}
	}
	return out
}

// TestEveryCredentialStateChangeIsClassified is the guard against a new way
// to change a credential that forgets the other replicas' caches: every
// method of ports.CredentialStore must be listed here as one that
// invalidates (and the test below proves its caller does) or as one that
// cannot change what a cached authentication allows. A new method fails this
// test until it is classified; classifying it as "invalidates" means wiring
// Service.InvalidateCredential or InvalidateOrg after its commit.
func TestEveryCredentialStateChangeIsClassified(t *testing.T) {
	t.Parallel()
	invalidates := []string{"RevokeCredential", "RevokeDomainCredentials"} // the latter: domain.Service.Delete, tested there
	leavesCacheValid := []string{
		"CreateCredential",     // a new key has no cache entry yet
		"GetCredentialByKeyID", // read
		"GetCredential",        // read
		"TouchCredential",      // LastUsedAt is not part of the principal
		"ListCredentials",      // read
	}
	storeType := reflect.TypeFor[ports.CredentialStore]()
	methods := make([]string, 0, storeType.NumMethod())
	for i := range storeType.NumMethod() {
		methods = append(methods, storeType.Method(i).Name)
	}
	classified := slices.Concat(invalidates, leavesCacheValid)
	slices.Sort(methods)
	slices.Sort(classified)
	assert.Equal(t, classified, methods, "classify the new CredentialStore method: does it change what a cached authentication allows?")
}

// TestRevokeInvalidatesThroughTheBus proves the "invalidates" side of the
// classification above: Revoke publishes exactly the revoked credential.
func TestRevokeInvalidatesThroughTheBus(t *testing.T) {
	t.Parallel()
	bus := memory.New()
	env := newFixture(t)
	svc := env.replica(bus, Config{})
	got := make(chan model.CredentialInvalidation, 4)
	sub, err := bus.Subscribe(t.Context(), func(inv model.CredentialInvalidation) { got <- inv }, func(bool) {})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Close() })

	key := env.create(env.adminA, CreateInput{Scopes: []string{"send:tx", "credential:write"}})
	_, err = svc.Revoke(t.Context(), env.adminA, string(key.Credential.ID), "")
	require.NoError(t, err)

	require.Len(t, got, 1)
	assert.Equal(t, model.CredentialInvalidation{OrgID: env.orgA, CredentialID: key.Credential.ID}, <-got)
}

// failAfterReader yields okBytes bytes and then fails.
type failAfterReader struct{ okBytes int }

func (r *failAfterReader) Read(p []byte) (int, error) {
	if r.okBytes <= 0 {
		return 0, errors.New("no entropy")
	}
	n := min(len(p), r.okBytes)
	r.okBytes -= n
	return n, nil
}

func TestNewReportsAnEntropyFailure(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	deps := Deps{
		Credentials: env.stores.Credentials, Organizations: env.stores.Organizations, Domains: env.stores.Domains, Idempotency: env.stores.Idempotency,
		Tx: env.mem, IDs: env.ids, Clock: env.clock, Audit: audit.NewRecorder(env.ids, env.clock),
		Logger: slog.New(slog.DiscardHandler), Config: Config{Argon2: cheap},
	}
	_, err := newService(deps, &failAfterReader{})
	require.ErrorContains(t, err, "cache key", "no entropy for the cache key")
	_, err = newService(deps, &failAfterReader{okBytes: sha256.Size})
	require.ErrorContains(t, err, "dummy secret", "no entropy for the dummy secret")
}

// failingMeter fails to create the named instrument kinds.
type failingMeter struct {
	metric.Meter
	counters, gauges bool
}

func (m failingMeter) Int64Counter(name string, opts ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	if m.counters {
		return nil, errors.New("no counters")
	}
	return m.Meter.Int64Counter(name, opts...)
}

func (m failingMeter) Int64ObservableGauge(name string, opts ...metric.Int64ObservableGaugeOption) (metric.Int64ObservableGauge, error) {
	if m.gauges {
		return nil, errors.New("no gauges")
	}
	return m.Meter.Int64ObservableGauge(name, opts...)
}

func TestNewReportsAMetricsFailure(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	deps := Deps{
		Credentials: env.stores.Credentials, Organizations: env.stores.Organizations, Domains: env.stores.Domains, Idempotency: env.stores.Idempotency,
		Tx: env.mem, IDs: env.ids, Clock: env.clock, Audit: audit.NewRecorder(env.ids, env.clock),
		Logger: slog.New(slog.DiscardHandler), Config: Config{Argon2: cheap}, Invalidations: memory.New(),
	}
	base := noop.NewMeterProvider().Meter("test")
	deps.Meter = failingMeter{Meter: base, counters: true}
	_, err := New(deps)
	require.ErrorContains(t, err, "no counters")
	deps.Meter = failingMeter{Meter: base, gauges: true}
	_, err = New(deps)
	require.ErrorContains(t, err, "no gauges")
}
