package webhook

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	sig "github.com/meghrazchi/concord/pkg/webhook"
)

func TestNewDispatcherRequiresDependencies(t *testing.T) {
	t.Parallel()
	_, err := NewDispatcher(DispatcherDeps{}, DispatcherConfig{})
	require.Error(t, err)
}

func TestDispatcherConfigDefaults(t *testing.T) {
	t.Parallel()
	c := DispatcherConfig{}.withDefaults()
	assert.Equal(t, DefaultTimeout, c.Timeout)
	assert.Equal(t, DefaultLease, c.Lease)
	assert.Equal(t, DefaultConcurrency, c.BatchSize, "a batch never exceeds the concurrency")
	assert.Equal(t, DefaultSchedule, c.Schedule)
	c = DispatcherConfig{Timeout: time.Minute, Lease: time.Second, BatchSize: 2, Concurrency: 4}.withDefaults()
	assert.Equal(t, 2*time.Minute, c.Lease, "the lease always outlives a request")
	assert.Equal(t, 2, c.BatchSize)
}

func TestBackoff(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	d := f.dispatcher(&fakePoster{}, DispatcherConfig{})
	want := []time.Duration{10 * time.Second, time.Minute, 10 * time.Minute, time.Hour, 6 * time.Hour, 6 * time.Hour}
	for i, w := range want {
		assert.Equal(t, w, d.Backoff(i+1), "attempt %d", i+1)
	}
	assert.Equal(t, 10*time.Second, d.Backoff(0))
}

// publish queues one event for org and returns it.
func (f *fixture) publish(org model.OrgID, typ model.WebhookEventType) model.OrgEvent {
	f.t.Helper()
	ev := model.OrgEvent{ID: model.NewEventID(f.newID()), Type: typ, OccurredAt: f.clock.Now(), Data: map[string]any{"k": "v"}}
	require.NoError(f.t, NewFanout(f.ids, f.clock).Publish(f.t.Context(), f.stores, org, []model.OrgEvent{ev}))
	return ev
}

func TestDispatchDeliversSignedRequests(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	registered := env.endpoint(env.adminA, "email.delivered")
	ev := env.publish(env.orgA, model.WebhookEmailDelivered)
	p := &fakePoster{}
	dispatcher := env.dispatcher(p, DispatcherConfig{})
	n, err := dispatcher.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	req := p.last()
	assert.Equal(t, registered.Endpoint.URL, req.URL)
	require.NoError(t, sig.Verify([]byte(registered.Secret), req.Headers[sig.SignatureHeader], req.Body, env.clock.Now(), 5*time.Minute),
		"receivers verify with the SDK")
	assert.Equal(t, string(ev.ID), req.Headers[sig.EventIDHeader])
	assert.Equal(t, "email.delivered", req.Headers[EventTypeHeader])
	assert.Equal(t, "application/json", req.Headers["Content-Type"])
	assert.Equal(t, UserAgent, req.Headers["User-Agent"])
	got := env.deliveries(env.orgA, registered.Endpoint.ID)
	require.Len(t, got, 1)
	assert.Equal(t, string(got[0].ID), req.Headers[DeliveryIDHeader])
	assert.Equal(t, model.WebhookDelivered, got[0].Status)
	assert.Equal(t, 200, got[0].LastHTTPCode)
	assert.Equal(t, 1, got[0].Attempts)

	n, err = dispatcher.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n, "a delivered delivery is never sent again")
}

func TestDispatchRetriesThenDeadLettersAndDisables(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	registered := env.endpoint(env.adminA, "email.delivered")
	env.publish(env.orgA, model.WebhookEmailDelivered)
	poster := &fakePoster{respond: func(ports.WebhookRequest) (ports.WebhookResponse, error) {
		return ports.WebhookResponse{StatusCode: 503}, nil
	}}
	dispatcher := env.dispatcher(poster, DispatcherConfig{})
	created := env.clock.Now()
	var waits []time.Duration
	for range 100 {
		n, err := dispatcher.RunOnce(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, n)
		got := env.deliveries(env.orgA, registered.Endpoint.ID)[0]
		assert.Equal(t, 503, got.LastHTTPCode)
		if got.Status == model.WebhookDLQ {
			break
		}
		require.Equal(t, model.WebhookRetrying, got.Status)
		waits = append(waits, got.NextRetryAt.Sub(env.clock.Now()))
		n, err = dispatcher.RunOnce(t.Context())
		require.NoError(t, err)
		require.Zero(t, n, "nothing is retried before its time")
		env.clock.Set(got.NextRetryAt)
	}
	require.GreaterOrEqual(t, len(waits), 6)
	assert.Equal(t, DefaultSchedule, waits[:5])
	assert.Equal(t, 6*time.Hour, waits[5])
	assert.Equal(t, created.Add(DefaultMaxAge), env.clock.Now(), "the last attempt happens exactly at 72h")
	e, err := env.stores.Webhooks.GetWebhookEndpoint(t.Context(), env.orgA, registered.Endpoint.ID)
	require.NoError(t, err)
	assert.False(t, e.Active, "an endpoint failing for 72h is disabled")
	assert.Equal(t, DisabledReason, e.DisabledReason)

	// New events for the disabled endpoint are not queued; queued ones go to
	// the dead-letter queue without a request.
	before := poster.count()
	env.publish(env.orgA, model.WebhookEmailDelivered)
	assert.Len(t, env.deliveries(env.orgA, registered.Endpoint.ID), 1)
	require.NoError(t, env.stores.Webhooks.EnqueueWebhookDeliveries(t.Context(), env.orgA, []model.WebhookDelivery{{
		ID: model.NewWebhookDeliveryID(env.newID()), OrgID: env.orgA, EndpointID: registered.Endpoint.ID, EventID: model.NewEventID(env.newID()),
		EventType: model.WebhookEmailDelivered, Payload: []byte(`{}`), Status: model.WebhookPending, CreatedAt: env.clock.Now(), NextRetryAt: env.clock.Now(),
	}}))
	_, err = dispatcher.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before, poster.count())
	for _, x := range env.deliveries(env.orgA, registered.Endpoint.ID) {
		assert.Equal(t, model.WebhookDLQ, x.Status)
	}
}

// TestReplayAfterTheOutageThatDisabledTheEndpoint is the regression test
// for docs/API.md §5 ("you can replay it once the receiver is fixed"): the
// 72 h outage that dead-letters a delivery also disables its endpoint, and
// the replay must still reach the fixed receiver.
func TestReplayAfterTheOutageThatDisabledTheEndpoint(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	registered := env.endpoint(env.adminA, "email.delivered")
	env.publish(env.orgA, model.WebhookEmailDelivered)
	down := true
	poster := &fakePoster{respond: func(ports.WebhookRequest) (ports.WebhookResponse, error) {
		if down {
			return ports.WebhookResponse{StatusCode: 503}, nil
		}
		return ports.WebhookResponse{StatusCode: 204}, nil
	}}
	dispatcher := env.dispatcher(poster, DispatcherConfig{})
	var dead model.WebhookDelivery
	for range 100 {
		_, err := dispatcher.RunOnce(t.Context())
		require.NoError(t, err)
		if dead = env.deliveries(env.orgA, registered.Endpoint.ID)[0]; dead.Status != model.WebhookRetrying {
			break
		}
		env.clock.Set(dead.NextRetryAt)
	}
	require.Equal(t, model.WebhookDLQ, dead.Status)
	endpoint, err := env.stores.Webhooks.GetWebhookEndpoint(t.Context(), env.orgA, registered.Endpoint.ID)
	require.NoError(t, err)
	require.False(t, endpoint.Active, "the outage disabled the endpoint")

	down = false
	replayed, err := env.svc.Replay(t.Context(), env.adminA, string(dead.ID), idemKey())
	require.NoError(t, err)
	n, err := dispatcher.RunOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	got, err := env.stores.Webhooks.GetWebhookDelivery(t.Context(), env.orgA, replayed.ID)
	require.NoError(t, err)
	assert.Equal(t, model.WebhookDelivered, got.Status, "the replay reaches the fixed receiver")
	assert.Equal(t, string(dead.EventID), poster.last().Headers["X-Concord-Event-Id"])
	endpoint, err = env.stores.Webhooks.GetWebhookEndpoint(t.Context(), env.orgA, registered.Endpoint.ID)
	require.NoError(t, err)
	assert.True(t, endpoint.Active, "and the endpoint receives new events again")
	assert.Empty(t, endpoint.DisabledReason)
}

func TestDispatchRecoversWhenTheEndpointAnswers(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	registered := env.endpoint(env.adminA, "email.delivered")
	env.publish(env.orgA, model.WebhookEmailDelivered)
	fail := true
	p := &fakePoster{respond: func(ports.WebhookRequest) (ports.WebhookResponse, error) {
		if fail {
			return ports.WebhookResponse{}, errors.New("connection refused")
		}
		return ports.WebhookResponse{StatusCode: 204}, nil
	}}
	dispatcher := env.dispatcher(p, DispatcherConfig{})
	_, err := dispatcher.RunOnce(t.Context())
	require.NoError(t, err)
	got := env.deliveries(env.orgA, registered.Endpoint.ID)[0]
	assert.Equal(t, model.WebhookRetrying, got.Status)
	assert.Zero(t, got.LastHTTPCode, "no response")
	endpoint, err := env.stores.Webhooks.GetWebhookEndpoint(t.Context(), env.orgA, registered.Endpoint.ID)
	require.NoError(t, err)
	assert.False(t, endpoint.FailingSince.IsZero())

	fail = false
	env.clock.Set(got.NextRetryAt)
	_, err = dispatcher.RunOnce(t.Context())
	require.NoError(t, err)
	got = env.deliveries(env.orgA, registered.Endpoint.ID)[0]
	assert.Equal(t, model.WebhookDelivered, got.Status)
	assert.Equal(t, 2, got.Attempts)
	endpoint, err = env.stores.Webhooks.GetWebhookEndpoint(t.Context(), env.orgA, registered.Endpoint.ID)
	require.NoError(t, err)
	assert.True(t, endpoint.FailingSince.IsZero(), "a success ends the failing run")
	assert.True(t, endpoint.Active)
}

func TestDispatchSkipsDeletedEndpointsAndUnreadableSecrets(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	poster := &fakePoster{}
	dispatcher := env.dispatcher(poster, DispatcherConfig{})

	// The secret cannot be opened: the delivery is retried, nothing is sent.
	broken := model.WebhookEndpoint{
		ID: model.NewWebhookEndpointID(env.newID()), OrgID: env.orgA, URL: "https://" + hookHost, Active: true,
		Events: []model.WebhookEventType{model.WebhookSendingPaused}, SecretSealed: []byte("garbage"), CreatedAt: epoch,
	}
	require.NoError(t, env.stores.Webhooks.CreateWebhookEndpoint(t.Context(), env.orgA, broken))
	env.publish(env.orgA, model.WebhookSendingPaused)
	_, err := dispatcher.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Zero(t, poster.count())
	assert.Equal(t, model.WebhookRetrying, env.deliveries(env.orgA, broken.ID)[0].Status)

	// A deleted endpoint takes its deliveries with it.
	c := env.endpoint(env.adminA, "sending.resumed")
	env.publish(env.orgA, model.WebhookSendingResumed)
	claimed, err := env.stores.Webhooks.ClaimWebhookDeliveries(t.Context(), env.clock.Now(), time.Second, 10)
	require.NoError(t, err)
	require.NoError(t, env.svc.Delete(t.Context(), env.adminA, string(c.Endpoint.ID), ""))
	for i := range claimed {
		dispatcher.process(t.Context(), &claimed[i])
	}
	assert.Zero(t, poster.count())
}

type failingClaims struct {
	ports.WebhookStore
}

func (failingClaims) ClaimWebhookDeliveries(context.Context, time.Time, time.Duration, int) ([]model.WebhookDelivery, error) {
	return nil, model.ErrUnavailable
}

func TestRunWakesAndStops(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	c := env.endpoint(env.adminA, "email.delivered")
	poster := &fakePoster{}
	d := env.dispatcher(poster, DispatcherConfig{PollInterval: time.Hour})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	env.publish(env.orgA, model.WebhookEmailDelivered)
	d.Wake()
	d.Wake() // never blocks
	require.Eventually(t, func() bool {
		got := env.deliveries(env.orgA, c.Endpoint.ID)
		return len(got) == 1 && got[0].Status == model.WebhookDelivered
	}, 5*time.Second, 10*time.Millisecond)
	cancel()
	require.NoError(t, <-done)

	// A failing claim is logged and retried; Run still stops cleanly.
	bad, err := NewDispatcher(DispatcherDeps{
		Webhooks: failingClaims{env.stores.Webhooks}, Keys: env.keys, Poster: poster, Clock: env.clock, Logger: slog.New(slog.DiscardHandler),
	}, DispatcherConfig{PollInterval: time.Millisecond})
	require.NoError(t, err)
	_, err = bad.RunOnce(t.Context())
	require.ErrorIs(t, err, model.ErrUnavailable)
	ctx, cancel = context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	require.NoError(t, bad.Run(ctx))
}

// flakyStore fails the dispatcher's reads and writes after the claim.
type flakyStore struct {
	ports.WebhookStore
	getErr, completeErr, healthErr error
}

func (s flakyStore) GetWebhookEndpoint(ctx context.Context, org model.OrgID, id model.WebhookEndpointID) (model.WebhookEndpoint, error) {
	if s.getErr != nil {
		return model.WebhookEndpoint{}, s.getErr
	}
	return s.WebhookStore.GetWebhookEndpoint(ctx, org, id)
}

func (s flakyStore) CompleteWebhookDelivery(ctx context.Context, org model.OrgID, id model.WebhookDeliveryID, res model.WebhookResult) (model.WebhookDelivery, error) {
	if s.completeErr != nil {
		return model.WebhookDelivery{}, s.completeErr
	}
	return s.WebhookStore.CompleteWebhookDelivery(ctx, org, id, res)
}

func (s flakyStore) RecordWebhookEndpointHealth(ctx context.Context, org model.OrgID, id model.WebhookEndpointID, ok bool, at time.Time, after time.Duration, reason string) (model.WebhookEndpoint, error) {
	if s.healthErr != nil {
		return model.WebhookEndpoint{}, s.healthErr
	}
	return s.WebhookStore.RecordWebhookEndpointHealth(ctx, org, id, ok, at, after, reason)
}

func TestDispatchSurvivesStoreFailures(t *testing.T) {
	t.Parallel()
	for name, store := range map[string]flakyStore{
		"endpoint lookup": {getErr: model.ErrUnavailable},
		"complete":        {completeErr: model.ErrUnavailable},
		"health":          {healthErr: model.ErrUnavailable},
	} {
		env := newFixture(t)
		registered := env.endpoint(env.adminA, "email.delivered")
		env.publish(env.orgA, model.WebhookEmailDelivered)
		store.WebhookStore = env.stores.Webhooks
		p := &fakePoster{}
		d, err := NewDispatcher(DispatcherDeps{
			Webhooks: store, Keys: env.keys, Poster: p, Clock: env.clock, Logger: slog.New(slog.DiscardHandler),
		}, DispatcherConfig{})
		require.NoError(t, err, name)
		n, err := d.RunOnce(t.Context())
		require.NoError(t, err, name)
		assert.Equal(t, 1, n, name)
		got := env.deliveries(env.orgA, registered.Endpoint.ID)[0]
		if store.healthErr != nil {
			assert.Equal(t, model.WebhookDelivered, got.Status, name)
			continue
		}
		assert.Equal(t, model.WebhookPending, got.Status, "%s: retried when the lease ends", name)
	}
}

// TestALateCompletionDoesNotOverwriteANewerClaim is the regression test for
// unfenced completions: a dispatcher whose lease expired while it stalled
// must not turn the newer claim's "delivered" back into "retrying", nor
// count its failure against the endpoint.
func TestALateCompletionDoesNotOverwriteANewerClaim(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	registered := env.endpoint(env.adminA, "email.delivered")
	env.publish(env.orgA, model.WebhookEmailDelivered)
	stalled, err := env.stores.Webhooks.ClaimWebhookDeliveries(t.Context(), env.clock.Now(), DefaultLease, 1)
	require.NoError(t, err)
	require.Len(t, stalled, 1)

	env.clock.Advance(DefaultLease)
	ok := &fakePoster{}
	n, err := env.dispatcher(ok, DispatcherConfig{}).RunOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, n, "the expired lease is claimed again")

	failing := &fakePoster{respond: func(ports.WebhookRequest) (ports.WebhookResponse, error) {
		return ports.WebhookResponse{StatusCode: 503}, nil
	}}
	env.dispatcher(failing, DispatcherConfig{}).process(t.Context(), &stalled[0])
	require.Equal(t, 1, failing.count(), "the stalled dispatcher still posted")
	got := env.deliveries(env.orgA, registered.Endpoint.ID)[0]
	assert.Equal(t, model.WebhookDelivered, got.Status, "the newer claim's result stands")
	assert.Equal(t, 2, got.Attempts)
	e, err := env.stores.Webhooks.GetWebhookEndpoint(t.Context(), env.orgA, registered.Endpoint.ID)
	require.NoError(t, err)
	assert.True(t, e.FailingSince.IsZero(), "the late failure is not counted against the endpoint")
}

// deadlineStore records the deadline of GetWebhookEndpoint calls.
type deadlineStore struct {
	ports.WebhookStore
	mu       sync.Mutex
	deadline time.Time
	has      bool
}

func (s *deadlineStore) GetWebhookEndpoint(ctx context.Context, org model.OrgID, id model.WebhookEndpointID) (model.WebhookEndpoint, error) {
	s.mu.Lock()
	s.deadline, s.has = ctx.Deadline()
	s.mu.Unlock()
	return s.WebhookStore.GetWebhookEndpoint(ctx, org, id)
}

func TestTheEndpointLookupIsBoundedWithinTheLease(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.endpoint(f.adminA, "email.delivered")
	f.publish(f.orgA, model.WebhookEmailDelivered)
	store := &deadlineStore{WebhookStore: f.stores.Webhooks}
	dispatcher, err := NewDispatcher(DispatcherDeps{
		Webhooks: store, Keys: f.keys, Poster: &fakePoster{}, Clock: f.clock, Logger: slog.New(slog.DiscardHandler),
	}, DispatcherConfig{})
	require.NoError(t, err)
	start := time.Now()
	_, err = dispatcher.RunOnce(t.Context())
	require.NoError(t, err)
	store.mu.Lock()
	defer store.mu.Unlock()
	require.True(t, store.has, "the lookup has a deadline")
	assert.WithinDuration(t, start.Add(dispatcher.prepareBudget()), store.deadline, time.Second)
	assert.Less(t, dispatcher.prepareBudget()+DefaultTimeout, DefaultLease, "lookup and POST fit in the lease")
}
