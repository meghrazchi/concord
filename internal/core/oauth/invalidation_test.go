package oauth

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/invalidation/memory"
	"github.com/meghrazchi/concord/internal/core/model"
)

// replica is a second Mail Core process over the fixture's store and the bus.
func (env *fixture) replica(t *testing.T, bus *memory.Bus, change func(*Deps, *Config)) *Service {
	t.Helper()
	return env.with(t, func(d *Deps, c *Config) {
		d.Invalidations = bus.OAuth()
		if change != nil {
			change(d, c)
		}
	})
}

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
// The fixture clock never advances unless a test advances it, so the cache
// TTL cannot be what ends B's cached token: only an invalidation can.
func twoReplicas(t *testing.T) (env *fixture, replicaA, replicaB *Service, bus *memory.Bus) {
	t.Helper()
	bus = memory.New()
	env = newFixture(t)
	replicaA, replicaB = env.replica(t, bus, nil), env.replica(t, bus, nil)
	run(t, replicaA)
	run(t, replicaB)
	return env, replicaA, replicaB, bus
}

func cachedTokens(svc *Service) int {
	svc.cache.mu.Lock()
	defer svc.cache.mu.Unlock()
	return len(svc.cache.entries)
}

// requireCachedAndValid authenticates token on svc and checks it is now cached.
func requireCachedAndValid(t *testing.T, svc *Service, token string) {
	t.Helper()
	_, err := svc.AuthenticateAccessToken(t.Context(), token, resource)
	require.NoError(t, err)
	require.Positive(t, cachedTokens(svc))
}

func requireRejected(t *testing.T, svc *Service, token, why string) {
	t.Helper()
	_, err := svc.AuthenticateAccessToken(t.Context(), token, resource)
	require.ErrorIs(t, err, model.ErrUnauthenticated, why)
}

func TestRevokingAnAccessTokenEvictsItOnTheOtherReplica(t *testing.T) {
	t.Parallel()
	env, replicaA, replicaB, _ := twoReplicas(t)
	client := env.register(t)
	revoked := env.tokens(t, client, env.ann, env.orgA, model.ScopeSendTx)
	sibling := env.tokens(t, client, env.carol, env.orgB, model.ScopeSendTx)
	for _, svc := range []*Service{replicaA, replicaB} {
		requireCachedAndValid(t, svc, revoked.AccessToken)
		requireCachedAndValid(t, svc, sibling.AccessToken)
	}

	require.NoError(t, replicaA.Revoke(t.Context(), env.c, string(client.ID), revoked.AccessToken))

	for name, svc := range map[string]*Service{"revoking replica": replicaA, "other replica": replicaB} {
		requireRejected(t, svc, revoked.AccessToken, name)
	}
	_, err := replicaB.AuthenticateAccessToken(t.Context(), sibling.AccessToken, resource)
	require.NoError(t, err, "a token of another grant is untouched")
}

func TestRevokingARefreshTokenEvictsTheGrantOnTheOtherReplica(t *testing.T) {
	t.Parallel()
	env, replicaA, replicaB, _ := twoReplicas(t)
	client := env.register(t)
	tok := env.tokens(t, client, env.ann, env.orgA, model.ScopeSendTx)
	requireCachedAndValid(t, replicaB, tok.AccessToken)

	require.NoError(t, replicaA.Revoke(t.Context(), env.c, string(client.ID), tok.RefreshToken))

	requireRejected(t, replicaB, tok.AccessToken, "the grant ended")
}

func TestRevokingAGrantEvictsItOnTheOtherReplica(t *testing.T) {
	t.Parallel()
	env, replicaA, replicaB, _ := twoReplicas(t)
	client := env.register(t)
	tok := env.tokens(t, client, env.ann, env.orgA, model.ScopeSendTx)
	requireCachedAndValid(t, replicaB, tok.AccessToken)
	grants, err := replicaA.ListGrants(t.Context(), "sess-ann@example.test")
	require.NoError(t, err)
	require.Len(t, grants, 1)

	require.NoError(t, replicaA.RevokeGrant(t.Context(), env.c, "sess-ann@example.test", string(grants[0].ID)))

	requireRejected(t, replicaB, tok.AccessToken, "the consent was withdrawn")
}

func TestARefreshTokenReplayEvictsTheGrantOnTheOtherReplica(t *testing.T) {
	t.Parallel()
	env, replicaA, replicaB, _ := twoReplicas(t)
	client := env.register(t)
	first := env.tokens(t, client, env.ann, env.orgA, model.ScopeSendTx)
	refresh := func(token string) (Tokens, error) {
		return replicaA.Token(t.Context(), env.c, TokenRequest{GrantType: GrantRefreshToken, ClientID: string(client.ID), RefreshToken: token})
	}
	rotated, err := refresh(first.RefreshToken)
	require.NoError(t, err)
	requireCachedAndValid(t, replicaB, rotated.AccessToken)

	_, err = refresh(first.RefreshToken)
	requireCode(t, err, ErrInvalidGrant, false)

	requireRejected(t, replicaB, rotated.AccessToken, "a replayed refresh token revokes the grant")
}

func TestARefreshByAFormerMemberEvictsTheGrantOnTheOtherReplica(t *testing.T) {
	t.Parallel()
	env, replicaA, replicaB, _ := twoReplicas(t)
	client := env.register(t)
	tok := env.tokens(t, client, env.bob, env.orgA, model.ScopeSendTx)
	requireCachedAndValid(t, replicaB, tok.AccessToken)
	require.NoError(t, env.ident.RemoveMember(t.Context(), env.orgA, env.ann.ID, env.bob.ID))

	_, err := replicaA.Token(t.Context(), env.c, TokenRequest{GrantType: GrantRefreshToken, ClientID: string(client.ID), RefreshToken: tok.RefreshToken})
	requireCode(t, err, ErrInvalidGrant, false)

	requireRejected(t, replicaB, tok.AccessToken, "the grant of a user who left ended")
}

func TestInvalidatingAClientEvictsItsTokensOnTheOtherReplica(t *testing.T) {
	t.Parallel()
	env, replicaA, replicaB, _ := twoReplicas(t)
	ending, staying := env.register(t), env.register(t)
	endingTok := env.tokens(t, ending, env.ann, env.orgA, model.ScopeSendTx)
	stayingTok := env.tokens(t, staying, env.carol, env.orgB, model.ScopeSendTx)
	requireCachedAndValid(t, replicaB, endingTok.AccessToken)
	requireCachedAndValid(t, replicaB, stayingTok.AccessToken)
	require.Equal(t, 2, cachedTokens(replicaB))

	replicaA.InvalidateClient(t.Context(), ending.ID)

	assert.Equal(t, 1, cachedTokens(replicaB), "only the tokens of the client are evicted")
}

func TestSuspendingAnOrganizationEvictsItsTokensOnTheOtherReplica(t *testing.T) {
	t.Parallel()
	env, replicaA, replicaB, _ := twoReplicas(t)
	client := env.register(t)
	suspended := env.tokens(t, client, env.ann, env.orgA, model.ScopeSendTx)
	unaffected := env.tokens(t, client, env.carol, env.orgB, model.ScopeSendTx)
	requireCachedAndValid(t, replicaB, suspended.AccessToken)
	requireCachedAndValid(t, replicaB, unaffected.AccessToken)
	_, err := env.mem.Stores().Organizations.SuspendOrganization(t.Context(), env.orgA, model.SuspendAbuse, env.clk.Now())
	require.NoError(t, err)
	_, err = replicaB.AuthenticateAccessToken(t.Context(), suspended.AccessToken, resource)
	require.NoError(t, err, "without an invalidation the cached token outlives the suspension")

	replicaA.InvalidateOrg(t.Context(), env.orgA)

	requireRejected(t, replicaB, suspended.AccessToken, "the organization is suspended")
	_, err = replicaB.AuthenticateAccessToken(t.Context(), unaffected.AccessToken, resource)
	require.NoError(t, err, "another organization is untouched")
}

func TestInvalidationRacingALookupIsNotCached(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	gen := env.svc.cache.generation()
	env.svc.InvalidateOrg(t.Context(), env.orgA)
	env.svc.cache.put(env.svc.cacheKey("token"), entryOf("ogr_a", "ocl_a", env.orgA, epoch.Add(time.Minute)), epoch, gen)
	assert.Zero(t, cachedTokens(env.svc), "a token loaded before the invalidation is refused")
}

// TestEachRevocationPublishesWhatItEnds proves the publish side: every way
// to end a token puts one invalidation naming exactly what ended on the bus.
func TestEachRevocationPublishesWhatItEnds(t *testing.T) {
	t.Parallel()
	bus := memory.New()
	env := newFixture(t)
	svc := env.replica(t, bus, nil)
	published := make(chan model.OAuthInvalidation, 8)
	sub, err := bus.OAuth().Subscribe(t.Context(), func(inv model.OAuthInvalidation) { published <- inv }, func(bool) {})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Close() })
	ctx := t.Context()
	next := func() model.OAuthInvalidation {
		t.Helper()
		require.Len(t, published, 1)
		return <-published
	}
	client := env.register(t)
	grantOf := func(sessionOf model.User) model.OAuthGrantID {
		grants, err := svc.ListGrants(ctx, "sess-"+sessionOf.Email)
		require.NoError(t, err)
		return grants[0].ID
	}

	tok := env.tokens(t, client, env.ann, env.orgA, model.ScopeSendTx)
	annGrant := grantOf(env.ann)
	require.NoError(t, svc.Revoke(ctx, env.c, string(client.ID), tok.AccessToken))
	assert.Equal(t, model.OAuthInvalidation{Scope: model.OAuthInvalidateGrant, GrantID: annGrant}, next(), "an access token publishes its grant")

	require.NoError(t, svc.Revoke(ctx, env.c, string(client.ID), tok.RefreshToken))
	assert.Equal(t, model.OAuthInvalidation{Scope: model.OAuthInvalidateGrant, GrantID: annGrant}, next(), "a refresh token publishes its grant")

	env.tokens(t, client, env.carol, env.orgB, model.ScopeSendTx)
	carolGrant := grantOf(env.carol)
	require.NoError(t, svc.RevokeGrant(ctx, env.c, "sess-carol@example.test", string(carolGrant)))
	assert.Equal(t, model.OAuthInvalidation{Scope: model.OAuthInvalidateGrant, GrantID: carolGrant}, next())

	svc.InvalidateClient(ctx, client.ID)
	assert.Equal(t, model.OAuthInvalidation{Scope: model.OAuthInvalidateClient, ClientID: client.ID}, next())
	svc.InvalidateOrg(ctx, env.orgA)
	assert.Equal(t, model.OAuthInvalidation{Scope: model.OAuthInvalidateOrg, OrgID: env.orgA}, next())

	// Revoking something unknown ends nothing and publishes nothing.
	require.NoError(t, svc.Revoke(ctx, env.c, string(client.ID), "not-a-token"))
	assert.Empty(t, published)
}

func TestUnsubscribedReplicaServesTheCacheOnlyBriefly(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	svc := env.replica(t, memory.New(), nil) // never run: no subscription yet
	client := env.register(t)
	tok := env.tokens(t, client, env.ann, env.orgA, model.ScopeSendTx)
	requireCachedAndValid(t, svc, tok.AccessToken)

	// Revoked in the store without a message reaching this replica.
	grants, err := env.svc.ListGrants(t.Context(), "sess-ann@example.test")
	require.NoError(t, err)
	_, err = env.store.RevokeOAuthGrant(t.Context(), env.ann.ID, grants[0].ID, env.clk.Now(), model.OAuthRevokedByUser)
	require.NoError(t, err)
	_, err = svc.AuthenticateAccessToken(t.Context(), tok.AccessToken, resource)
	require.NoError(t, err, "a fresh entry is still served while degraded")

	env.clk.Advance(DefaultDegradedCacheTTL)
	requireRejected(t, svc, tok.AccessToken, "without a subscription a revocation is seen after the degraded TTL, not the full one")
	assert.Less(t, DefaultDegradedCacheTTL, DefaultCacheTTL)
}

func TestNegativeDegradedTTLServesNothingFromTheCache(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	svc := env.replica(t, memory.New(), func(_ *Deps, c *Config) { c.DegradedCacheTTL = -1 }) // not subscribed: degraded
	client := env.register(t)
	tok := env.tokens(t, client, env.ann, env.orgA, model.ScopeSendTx)
	requireCachedAndValid(t, svc, tok.AccessToken)
	grants, err := env.svc.ListGrants(t.Context(), "sess-ann@example.test")
	require.NoError(t, err)
	_, err = env.store.RevokeOAuthGrant(t.Context(), env.ann.ID, grants[0].ID, env.clk.Now(), model.OAuthRevokedByUser)
	require.NoError(t, err)

	requireRejected(t, svc, tok.AccessToken, "no entry is served while degraded")
}

func TestBusOutageDegradesAndRecoveryDropsTheCache(t *testing.T) {
	t.Parallel()
	env, _, replicaB, bus := twoReplicas(t)
	client := env.register(t)
	tok := env.tokens(t, client, env.ann, env.orgA, model.ScopeSendTx)
	requireCachedAndValid(t, replicaB, tok.AccessToken)

	bus.SetDown(true)
	assert.False(t, replicaB.inval.subscribed.Load())
	grants, err := env.svc.ListGrants(t.Context(), "sess-ann@example.test")
	require.NoError(t, err)
	_, err = env.store.RevokeOAuthGrant(t.Context(), env.ann.ID, grants[0].ID, env.clk.Now(), model.OAuthRevokedByUser)
	require.NoError(t, err)
	env.clk.Advance(DefaultDegradedCacheTTL)
	requireRejected(t, replicaB, tok.AccessToken, "degraded: the entry is no longer served after the short TTL")

	other := env.tokens(t, client, env.carol, env.orgB, model.ScopeSendTx)
	requireCachedAndValid(t, replicaB, other.AccessToken)
	bus.SetDown(false)
	assert.True(t, replicaB.inval.subscribed.Load())
	assert.Zero(t, cachedTokens(replicaB), "the subscription is back: messages may have been missed, so the cache is dropped")
}

func TestRevokeSucceedsWhenThePublishFails(t *testing.T) {
	t.Parallel()
	env, replicaA, _, bus := twoReplicas(t)
	client := env.register(t)
	tok := env.tokens(t, client, env.ann, env.orgA, model.ScopeSendTx)
	requireCachedAndValid(t, replicaA, tok.AccessToken)

	bus.SetDown(true)
	require.NoError(t, replicaA.Revoke(t.Context(), env.c, string(client.ID), tok.AccessToken),
		"the revocation committed; the failed publish is only logged")

	requireRejected(t, replicaA, tok.AccessToken, "the local cache was invalidated anyway")
	assert.Contains(t, env.logs.String(), "oauth invalidation not published")
}

func TestMalformedAndUnknownInvalidationsAreDropped(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	client := env.register(t)
	tok := env.tokens(t, client, env.ann, env.orgA, model.ScopeSendTx)
	requireCachedAndValid(t, env.svc, tok.AccessToken)

	for name, bad := range map[string]model.OAuthInvalidation{
		"zero value (undecodable body)": {},
		"scope from a newer release":    {Scope: "device", OrgID: env.orgA},
		"grant without an ID":           {Scope: model.OAuthInvalidateGrant},
		"grant with a malformed ID":     {Scope: model.OAuthInvalidateGrant, GrantID: "x"},
		"client with a malformed ID":    {Scope: model.OAuthInvalidateClient, ClientID: "x"},
		"org with a malformed ID":       {Scope: model.OAuthInvalidateOrg, OrgID: "x"},
		"scope and ID of another kind":  {Scope: model.OAuthInvalidateOrg, GrantID: "ogr_x"},
	} {
		env.svc.applyInvalidation(bad)
		assert.Equal(t, 1, cachedTokens(env.svc), "%s evicts nothing", name)
	}
	assert.Contains(t, env.logs.String(), "oauth invalidation dropped")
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
	svc := env.replica(t, bus, nil)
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
	svc := env.replica(t, bus, nil)
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan error, 1)
	go func() { done <- svc.RunInvalidation(ctx) }()
	cancel()
	require.NoError(t, <-done)
}

type failingCloser struct{}

func (failingCloser) Close() error { return errors.New("close failed") }

// closeFailBus subscribes fine but fails to close.
type closeFailBus struct{ memory.OAuthBus }

func (*closeFailBus) Subscribe(_ context.Context, _ func(model.OAuthInvalidation), onHealth func(bool)) (io.Closer, error) {
	onHealth(true)
	return failingCloser{}, nil
}

func TestRunInvalidationReportsACloseFailure(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	svc := env.with(t, func(d *Deps, _ *Config) { d.Invalidations = &closeFailBus{} })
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
	other := env.with(t, nil)
	token := "cat_abcdefghijklmnopqrstuvwxyz"
	assert.NotEqual(t, cacheKey(sha256.Sum256([]byte(token))), env.svc.cacheKey(token), "no plain digest of a token")
	key := env.svc.cacheKey(token)
	assert.Equal(t, key, env.svc.cacheKey(token), "stable within a process")
	assert.NotEqual(t, key, other.cacheKey(token), "each process has its own key")
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("no entropy") }

func TestCacheKeyNeedsEntropy(t *testing.T) {
	t.Parallel()
	_, err := newCacheMAC(failingReader{})
	require.ErrorContains(t, err, "cache key")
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
	base := noop.NewMeterProvider().Meter("test")
	deps, cfg := env.deps, Config{Resources: []string{resource}}
	deps.Invalidations = memory.New().OAuth()

	deps.Meter = failingMeter{Meter: base, counters: true}
	_, err := New(deps, cfg)
	require.ErrorContains(t, err, "no counters")
	deps.Meter = failingMeter{Meter: base, gauges: true}
	_, err = New(deps, cfg)
	require.ErrorContains(t, err, "no gauges")
	deps.Meter = failingMeter{Meter: base}
	_, err = New(deps, cfg)
	require.NoError(t, err)
}

func TestInvalidationMetrics(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	bus := memory.New()
	env := newFixture(t)
	svc := env.replica(t, bus, func(d *Deps, _ *Config) { d.Meter = meter })

	gauge := func() int64 { return collect(t, reader)["concord_oauth_invalidation_subscribed"] }
	assert.Equal(t, int64(0), gauge(), "not subscribed before the loop runs")
	run(t, svc)
	assert.Equal(t, int64(1), gauge())

	client := env.register(t)
	tok := env.tokens(t, client, env.ann, env.orgA, model.ScopeSendTx)
	requireCachedAndValid(t, svc, tok.AccessToken)
	svc.InvalidateOrg(t.Context(), env.orgA) // evicts locally; the own message then finds nothing left
	requireCachedAndValid(t, svc, tok.AccessToken)
	// A message from another replica evicts the entry the local call did not.
	require.NoError(t, bus.OAuth().Publish(t.Context(), model.OAuthInvalidation{Scope: model.OAuthInvalidateOrg, OrgID: env.orgA}))
	svc.applyInvalidation(model.OAuthInvalidation{})
	bus.SetDown(true)
	assert.Equal(t, int64(0), gauge(), "unsubscribed after the outage")
	svc.InvalidateOrg(t.Context(), env.orgA) // publish fails

	got := collect(t, reader)
	assert.Equal(t, int64(2), got["concord_oauth_invalidations_published_total"], "one ok, one error")
	assert.Equal(t, int64(3), got["concord_oauth_invalidations_received_total"], "the own message, the other replica's and the malformed one")
	assert.Equal(t, int64(1), got["concord_oauth_invalidations_applied_total"], "the bus message evicted the re-cached token")
	assert.GreaterOrEqual(t, got["concord_oauth_invalidation_resyncs_total"], int64(1))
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
