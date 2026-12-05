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
	f := newFixture(t)
	c := f.endpoint(f.adminA, "email.delivered")
	ev := f.publish(f.orgA, model.WebhookEmailDelivered)
	p := &fakePoster{}
	d := f.dispatcher(p, DispatcherConfig{})
	n, err := d.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	req := p.last()
	assert.Equal(t, c.Endpoint.URL, req.URL)
	require.NoError(t, sig.Verify([]byte(c.Secret), req.Headers[sig.SignatureHeader], req.Body, f.clock.Now(), 5*time.Minute),
		"receivers verify with the SDK")
	assert.Equal(t, string(ev.ID), req.Headers[sig.EventIDHeader])
	assert.Equal(t, "email.delivered", req.Headers[EventTypeHeader])
	assert.Equal(t, "application/json", req.Headers["Content-Type"])
	assert.Equal(t, UserAgent, req.Headers["User-Agent"])
	got := f.deliveries(f.orgA, c.Endpoint.ID)
	require.Len(t, got, 1)
	assert.Equal(t, string(got[0].ID), req.Headers[DeliveryIDHeader])
	assert.Equal(t, model.WebhookDelivered, got[0].Status)
	assert.Equal(t, 200, got[0].LastHTTPCode)
	assert.Equal(t, 1, got[0].Attempts)

	n, err = d.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n, "a delivered delivery is never sent again")
}

func TestDispatchRetriesThenDeadLettersAndDisables(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.endpoint(f.adminA, "email.delivered")
	f.publish(f.orgA, model.WebhookEmailDelivered)
	p := &fakePoster{respond: func(ports.WebhookRequest) (ports.WebhookResponse, error) {
		return ports.WebhookResponse{StatusCode: 503}, nil
	}}
	d := f.dispatcher(p, DispatcherConfig{})
	created := f.clock.Now()
	var waits []time.Duration
	for range 100 {
		n, err := d.RunOnce(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, n)
		got := f.deliveries(f.orgA, c.Endpoint.ID)[0]
		assert.Equal(t, 503, got.LastHTTPCode)
		if got.Status == model.WebhookDLQ {
			break
		}
		require.Equal(t, model.WebhookRetrying, got.Status)
		waits = append(waits, got.NextRetryAt.Sub(f.clock.Now()))
		n, err = d.RunOnce(t.Context())
		require.NoError(t, err)
		require.Zero(t, n, "nothing is retried before its time")
		f.clock.Set(got.NextRetryAt)
	}
	require.GreaterOrEqual(t, len(waits), 6)
	assert.Equal(t, DefaultSchedule, waits[:5])
	assert.Equal(t, 6*time.Hour, waits[5])
	assert.Equal(t, created.Add(DefaultMaxAge), f.clock.Now(), "the last attempt happens exactly at 72h")
	e, err := f.stores.Webhooks.GetWebhookEndpoint(t.Context(), f.orgA, c.Endpoint.ID)
	require.NoError(t, err)
	assert.False(t, e.Active, "an endpoint failing for 72h is disabled")
	assert.Equal(t, DisabledReason, e.DisabledReason)

	// New events for the disabled endpoint are not queued; queued ones go to
	// the dead-letter queue without a request.
	before := p.count()
	f.publish(f.orgA, model.WebhookEmailDelivered)
	assert.Len(t, f.deliveries(f.orgA, c.Endpoint.ID), 1)
	require.NoError(t, f.stores.Webhooks.EnqueueWebhookDeliveries(t.Context(), f.orgA, []model.WebhookDelivery{{
		ID: model.NewWebhookDeliveryID(f.newID()), OrgID: f.orgA, EndpointID: c.Endpoint.ID, EventID: model.NewEventID(f.newID()),
		EventType: model.WebhookEmailDelivered, Payload: []byte(`{}`), Status: model.WebhookPending, CreatedAt: f.clock.Now(), NextRetryAt: f.clock.Now(),
	}}))
	_, err = d.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before, p.count())
	for _, x := range f.deliveries(f.orgA, c.Endpoint.ID) {
		assert.Equal(t, model.WebhookDLQ, x.Status)
	}
}

// TestReplayAfterTheOutageThatDisabledTheEndpoint is the regression test
// for docs/API.md §5 ("you can replay it once the receiver is fixed"): the
// 72 h outage that dead-letters a delivery also disables its endpoint, and
// the replay must still reach the fixed receiver.
func TestReplayAfterTheOutageThatDisabledTheEndpoint(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.endpoint(f.adminA, "email.delivered")
	f.publish(f.orgA, model.WebhookEmailDelivered)
	down := true
	p := &fakePoster{respond: func(ports.WebhookRequest) (ports.WebhookResponse, error) {
		if down {
			return ports.WebhookResponse{StatusCode: 503}, nil
		}
		return ports.WebhookResponse{StatusCode: 204}, nil
	}}
	d := f.dispatcher(p, DispatcherConfig{})
	var dead model.WebhookDelivery
	for range 100 {
		_, err := d.RunOnce(t.Context())
		require.NoError(t, err)
		if dead = f.deliveries(f.orgA, c.Endpoint.ID)[0]; dead.Status != model.WebhookRetrying {
			break
		}
		f.clock.Set(dead.NextRetryAt)
	}
	require.Equal(t, model.WebhookDLQ, dead.Status)
	e, err := f.stores.Webhooks.GetWebhookEndpoint(t.Context(), f.orgA, c.Endpoint.ID)
	require.NoError(t, err)
	require.False(t, e.Active, "the outage disabled the endpoint")

	down = false
	replayed, err := f.svc.Replay(t.Context(), f.adminA, string(dead.ID), idemKey())
	require.NoError(t, err)
	n, err := d.RunOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	got, err := f.stores.Webhooks.GetWebhookDelivery(t.Context(), f.orgA, replayed.ID)
	require.NoError(t, err)
	assert.Equal(t, model.WebhookDelivered, got.Status, "the replay reaches the fixed receiver")
	assert.Equal(t, string(dead.EventID), p.last().Headers["X-Concord-Event-Id"])
	e, err = f.stores.Webhooks.GetWebhookEndpoint(t.Context(), f.orgA, c.Endpoint.ID)
	require.NoError(t, err)
	assert.True(t, e.Active, "and the endpoint receives new events again")
	assert.Empty(t, e.DisabledReason)
}

func TestDispatchRecoversWhenTheEndpointAnswers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.endpoint(f.adminA, "email.delivered")
	f.publish(f.orgA, model.WebhookEmailDelivered)
	fail := true
	p := &fakePoster{respond: func(ports.WebhookRequest) (ports.WebhookResponse, error) {
		if fail {
			return ports.WebhookResponse{}, errors.New("connection refused")
		}
		return ports.WebhookResponse{StatusCode: 204}, nil
	}}
	d := f.dispatcher(p, DispatcherConfig{})
	_, err := d.RunOnce(t.Context())
	require.NoError(t, err)
	got := f.deliveries(f.orgA, c.Endpoint.ID)[0]
	assert.Equal(t, model.WebhookRetrying, got.Status)
	assert.Zero(t, got.LastHTTPCode, "no response")
	e, err := f.stores.Webhooks.GetWebhookEndpoint(t.Context(), f.orgA, c.Endpoint.ID)
	require.NoError(t, err)
	assert.False(t, e.FailingSince.IsZero())

	fail = false
	f.clock.Set(got.NextRetryAt)
	_, err = d.RunOnce(t.Context())
	require.NoError(t, err)
	got = f.deliveries(f.orgA, c.Endpoint.ID)[0]
	assert.Equal(t, model.WebhookDelivered, got.Status)
	assert.Equal(t, 2, got.Attempts)
	e, err = f.stores.Webhooks.GetWebhookEndpoint(t.Context(), f.orgA, c.Endpoint.ID)
	require.NoError(t, err)
	assert.True(t, e.FailingSince.IsZero(), "a success ends the failing run")
	assert.True(t, e.Active)
}

func TestDispatchSkipsDeletedEndpointsAndUnreadableSecrets(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := &fakePoster{}
	d := f.dispatcher(p, DispatcherConfig{})

	// The secret cannot be opened: the delivery is retried, nothing is sent.
	broken := model.WebhookEndpoint{
		ID: model.NewWebhookEndpointID(f.newID()), OrgID: f.orgA, URL: "https://" + hookHost, Active: true,
		Events: []model.WebhookEventType{model.WebhookSendingPaused}, SecretSealed: []byte("garbage"), CreatedAt: epoch,
	}
	require.NoError(t, f.stores.Webhooks.CreateWebhookEndpoint(t.Context(), f.orgA, broken))
	f.publish(f.orgA, model.WebhookSendingPaused)
	_, err := d.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Zero(t, p.count())
	assert.Equal(t, model.WebhookRetrying, f.deliveries(f.orgA, broken.ID)[0].Status)

	// A deleted endpoint takes its deliveries with it.
	c := f.endpoint(f.adminA, "sending.resumed")
	f.publish(f.orgA, model.WebhookSendingResumed)
	claimed, err := f.stores.Webhooks.ClaimWebhookDeliveries(t.Context(), f.clock.Now(), time.Second, 10)
	require.NoError(t, err)
	require.NoError(t, f.svc.Delete(t.Context(), f.adminA, string(c.Endpoint.ID), ""))
	for i := range claimed {
		d.process(t.Context(), &claimed[i])
	}
	assert.Zero(t, p.count())
}

type failingClaims struct {
	ports.WebhookStore
}

func (failingClaims) ClaimWebhookDeliveries(context.Context, time.Time, time.Duration, int) ([]model.WebhookDelivery, error) {
	return nil, model.ErrUnavailable
}

func TestRunWakesAndStops(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.endpoint(f.adminA, "email.delivered")
	p := &fakePoster{}
	d := f.dispatcher(p, DispatcherConfig{PollInterval: time.Hour})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	f.publish(f.orgA, model.WebhookEmailDelivered)
	d.Wake()
	d.Wake() // never blocks
	require.Eventually(t, func() bool {
		got := f.deliveries(f.orgA, c.Endpoint.ID)
		return len(got) == 1 && got[0].Status == model.WebhookDelivered
	}, 5*time.Second, 10*time.Millisecond)
	cancel()
	require.NoError(t, <-done)

	// A failing claim is logged and retried; Run still stops cleanly.
	bad, err := NewDispatcher(DispatcherDeps{
		Webhooks: failingClaims{f.stores.Webhooks}, Keys: f.keys, Poster: p, Clock: f.clock, Logger: slog.New(slog.DiscardHandler),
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
	for name, s := range map[string]flakyStore{
		"endpoint lookup": {getErr: model.ErrUnavailable},
		"complete":        {completeErr: model.ErrUnavailable},
		"health":          {healthErr: model.ErrUnavailable},
	} {
		f := newFixture(t)
		c := f.endpoint(f.adminA, "email.delivered")
		f.publish(f.orgA, model.WebhookEmailDelivered)
		s.WebhookStore = f.stores.Webhooks
		p := &fakePoster{}
		d, err := NewDispatcher(DispatcherDeps{
			Webhooks: s, Keys: f.keys, Poster: p, Clock: f.clock, Logger: slog.New(slog.DiscardHandler),
		}, DispatcherConfig{})
		require.NoError(t, err, name)
		n, err := d.RunOnce(t.Context())
		require.NoError(t, err, name)
		assert.Equal(t, 1, n, name)
		got := f.deliveries(f.orgA, c.Endpoint.ID)[0]
		if s.healthErr != nil {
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
	f := newFixture(t)
	c := f.endpoint(f.adminA, "email.delivered")
	f.publish(f.orgA, model.WebhookEmailDelivered)
	stalled, err := f.stores.Webhooks.ClaimWebhookDeliveries(t.Context(), f.clock.Now(), DefaultLease, 1)
	require.NoError(t, err)
	require.Len(t, stalled, 1)

	f.clock.Advance(DefaultLease)
	ok := &fakePoster{}
	n, err := f.dispatcher(ok, DispatcherConfig{}).RunOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, n, "the expired lease is claimed again")

	failing := &fakePoster{respond: func(ports.WebhookRequest) (ports.WebhookResponse, error) {
		return ports.WebhookResponse{StatusCode: 503}, nil
	}}
	f.dispatcher(failing, DispatcherConfig{}).process(t.Context(), &stalled[0])
	require.Equal(t, 1, failing.count(), "the stalled dispatcher still posted")
	got := f.deliveries(f.orgA, c.Endpoint.ID)[0]
	assert.Equal(t, model.WebhookDelivered, got.Status, "the newer claim's result stands")
	assert.Equal(t, 2, got.Attempts)
	e, err := f.stores.Webhooks.GetWebhookEndpoint(t.Context(), f.orgA, c.Endpoint.ID)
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
	s := &deadlineStore{WebhookStore: f.stores.Webhooks}
	d, err := NewDispatcher(DispatcherDeps{
		Webhooks: s, Keys: f.keys, Poster: &fakePoster{}, Clock: f.clock, Logger: slog.New(slog.DiscardHandler),
	}, DispatcherConfig{})
	require.NoError(t, err)
	start := time.Now()
	_, err = d.RunOnce(t.Context())
	require.NoError(t, err)
	s.mu.Lock()
	defer s.mu.Unlock()
	require.True(t, s.has, "the lookup has a deadline")
	assert.WithinDuration(t, start.Add(d.prepareBudget()), s.deadline, time.Second)
	assert.Less(t, d.prepareBudget()+DefaultTimeout, DefaultLease, "lookup and POST fit in the lease")
}
