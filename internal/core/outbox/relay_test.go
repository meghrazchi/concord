package outbox_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/delivery"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/outbox"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

const orgID model.OrgID = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A"

var startTime = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

type fakeDispatcher struct {
	mu       sync.Mutex
	fail     error
	calls    []model.MessageID
	hold     time.Duration
	inFlight atomic.Int32
	maxSeen  atomic.Int32
}

func (f *fakeDispatcher) Dispatch(_ context.Context, _ model.OrgID, id model.MessageID, _ model.Stream) error {
	n := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for {
		m := f.maxSeen.Load()
		if n <= m || f.maxSeen.CompareAndSwap(m, n) {
			break
		}
	}
	if f.hold > 0 {
		time.Sleep(f.hold) // virtual time inside synctest bubbles
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, id)
	return f.fail
}

func (f *fakeDispatcher) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type fixture struct {
	store *memory.Store
	disp  *fakeDispatcher
	clock ports.Clock
	deps  outbox.Deps
}

func newFixture(t *testing.T, clk ports.Clock) *fixture {
	t.Helper()
	f := &fixture{store: memory.New(), disp: &fakeDispatcher{}, clock: clk}
	require.NoError(t, f.store.CreateOrganization(t.Context(), model.Organization{ID: orgID, Slug: "acme", CreatedAt: startTime}))
	f.deps = outbox.Deps{
		Outbox: f.store, Transactor: f.store, Dispatcher: f.disp, IDs: idgen.New(clk), Clock: clk,
		Logger: slog.New(slog.DiscardHandler),
	}
	return f
}

func msgID(i int) model.MessageID {
	return model.MessageID("msg_01JE5Z3W3Q8V7K2N4M6P8R0T" + string(rune('A'+i/10)) + string(rune('0'+i%10)))
}

func (f *fixture) enqueue(t *testing.T, i int) model.MessageID {
	t.Helper()
	id := msgID(i)
	now := f.clock.Now()
	require.NoError(t, f.store.CreateMessage(t.Context(), orgID, model.Message{
		ID: id, OrgID: orgID, Stream: model.StreamTransactional, CreatedAt: now,
		Recipients: []model.Recipient{
			{Email: "a@x.org", Status: model.RecipientDeferred, LastEventAt: now},
			{Email: "b@x.org", Status: model.RecipientSent, LastEventAt: now},
		},
	}))
	require.NoError(t, f.store.Enqueue(t.Context(), orgID, model.OutboxEntry{
		OrgID: orgID, MessageID: id, Stream: model.StreamTransactional, CreatedAt: now,
	}))
	return id
}

func (f *fixture) relay(t *testing.T, cfg outbox.Config) *outbox.Relay {
	t.Helper()
	r, err := outbox.New(f.deps, cfg)
	require.NoError(t, err)
	return r
}

func (f *fixture) claimable(t *testing.T, at time.Time) []model.OutboxEntry {
	t.Helper()
	// Claim inside a rolled-back transaction so the probe changes nothing.
	var out []model.OutboxEntry
	probe := errors.New("probe")
	err := f.store.InTenantTx(t.Context(), orgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		out, err = tx.Outbox.Claim(ctx, at, time.Second, 100)
		require.NoError(t, err)
		return probe
	})
	require.ErrorIs(t, err, probe)
	return out
}

func TestNewRequiresDeps(t *testing.T) {
	t.Parallel()
	_, err := outbox.New(outbox.Deps{}, outbox.Config{})
	require.Error(t, err)
}

func TestBackoff(t *testing.T) {
	t.Parallel()
	r := newFixture(t, clock.NewManual(startTime)).relay(t, outbox.Config{BaseBackoff: 10 * time.Second, MaxBackoff: time.Minute})
	for attempt, want := range map[int]time.Duration{
		1: 10 * time.Second, 2: 20 * time.Second, 3: 40 * time.Second, 4: time.Minute, 8: time.Minute,
	} {
		assert.Equal(t, want, r.Backoff(attempt), attempt)
	}
	d := newFixture(t, clock.NewManual(startTime)).relay(t, outbox.Config{})
	assert.Equal(t, outbox.DefaultBaseBackoff, d.Backoff(1))
	assert.Equal(t, outbox.DefaultMaxBackoff, d.Backoff(20))
}

func TestDispatchSuccessAcks(t *testing.T) {
	t.Parallel()
	clk := clock.NewManual(startTime)
	f := newFixture(t, clk)
	id := f.enqueue(t, 1)
	n, err := f.relay(t, outbox.Config{}).RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []model.MessageID{id}, f.disp.calls)
	assert.Empty(t, f.claimable(t, startTime.Add(time.Hour)))
}

// reschedulingStore adds outbox.Rescheduler to the memory driver. It keeps
// the entries it claimed so it can re-enqueue them with their attempt count.
type reschedulingStore struct {
	*memory.Store
	mu      sync.Mutex
	claimed map[model.MessageID]model.OutboxEntry
}

func (s *reschedulingStore) Claim(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]model.OutboxEntry, error) {
	got, err := s.Store.Claim(ctx, now, lease, limit)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range got {
		s.claimed[e.MessageID] = e
	}
	return got, err
}

func (s *reschedulingStore) Reschedule(ctx context.Context, orgID model.OrgID, id model.MessageID, notBefore time.Time) error {
	s.mu.Lock()
	e := s.claimed[id]
	s.mu.Unlock()
	e.LeaseUntil = notBefore
	return s.InTenantTx(ctx, orgID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Outbox.Ack(ctx, orgID, id); err != nil {
			return err
		}
		return tx.Outbox.Enqueue(ctx, orgID, e)
	})
}

type rescheduleFails struct{ ports.OutboxStore }

func (rescheduleFails) Reschedule(context.Context, model.OrgID, model.MessageID, time.Time) error {
	return errors.New("db down")
}

func TestFailureKeepsEntryWithBackoff(t *testing.T) {
	t.Parallel()
	clk := clock.NewManual(startTime)
	fixture := newFixture(t, clk)
	fixture.deps.Outbox = &reschedulingStore{Store: fixture.store, claimed: map[model.MessageID]model.OutboxEntry{}}
	fixture.disp.fail = model.ErrUnavailable
	fixture.enqueue(t, 1)
	r := fixture.relay(t, outbox.Config{BaseBackoff: 10 * time.Second, Lease: time.Second})

	_, err := r.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Empty(t, fixture.claimable(t, startTime.Add(9*time.Second)), "hidden during the backoff")
	got := fixture.claimable(t, startTime.Add(10*time.Second))
	require.Len(t, got, 1)
	assert.Equal(t, 2, got[0].Attempts, "the attempt count is kept")

	clk.Advance(10 * time.Second)
	_, err = r.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Empty(t, fixture.claimable(t, clk.Now().Add(19*time.Second)), "the backoff doubles")
	assert.Len(t, fixture.claimable(t, clk.Now().Add(20*time.Second)), 1)
}

func TestFailureWithoutReschedulerRetriesAfterLease(t *testing.T) {
	t.Parallel()
	clk := clock.NewManual(startTime)
	fixture := newFixture(t, clk)
	fixture.disp.fail = model.ErrUnavailable
	fixture.enqueue(t, 1)
	r := fixture.relay(t, outbox.Config{Lease: time.Minute, BaseBackoff: time.Hour})
	for attempt := 1; attempt <= 3; attempt++ {
		_, err := r.RunOnce(t.Context())
		require.NoError(t, err)
		assert.Empty(t, fixture.claimable(t, clk.Now().Add(59*time.Second)), "hidden while the lease runs")
		got := fixture.claimable(t, clk.Now().Add(time.Minute))
		require.Len(t, got, 1)
		assert.Equal(t, attempt+1, got[0].Attempts, "Claim keeps counting attempts")
		clk.Advance(time.Minute)
	}
	assert.Equal(t, 3, fixture.disp.count())
}

func TestPermanentErrorsGiveUpAtOnce(t *testing.T) {
	t.Parallel()
	for name, cause := range map[string]error{
		"not found": fmt.Errorf("delivery: loading message: %w", model.ErrNotFound),
		"invalid":   fmt.Errorf("delivery: content larger than the limit: %w", model.ErrInvalid),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			clk := clock.NewManual(startTime)
			f := newFixture(t, clk)
			f.disp.fail = cause
			id := f.enqueue(t, 1)
			_, err := f.relay(t, outbox.Config{}).RunOnce(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 1, f.disp.count())
			assert.Empty(t, f.claimable(t, clk.Now().Add(time.Hour)), "acknowledged after one attempt")
			m, err := f.store.GetMessage(t.Context(), orgID, id)
			require.NoError(t, err)
			assert.Equal(t, model.RecipientBounced, m.Recipients[0].Status)
		})
	}
}

func TestExpiredContentBouncesWithItsDetail(t *testing.T) {
	t.Parallel()
	clk := clock.NewManual(startTime)
	f := newFixture(t, clk)
	f.disp.fail = fmt.Errorf("delivery: opening content: %w", delivery.ErrContentExpired)
	id := f.enqueue(t, 1)
	_, err := f.relay(t, outbox.Config{}).RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, f.disp.count(), "not retried")
	assert.Empty(t, f.claimable(t, clk.Now().Add(time.Hour)), "acknowledged after one attempt")
	events, err := f.store.ListMessageEvents(t.Context(), orgID, id, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, events.Items, 1)
	assert.Equal(t, model.EventBounced, events.Items[0].Type)
	assert.Equal(t, delivery.ContentExpiredDetail, events.Items[0].Detail)
}

func TestExhaustedAttemptsBounce(t *testing.T) {
	t.Parallel()
	clk := clock.NewManual(startTime)
	fixture := newFixture(t, clk)
	fixture.disp.fail = errors.New("relay down")
	id := fixture.enqueue(t, 1)
	r := fixture.relay(t, outbox.Config{MaxAttempts: 2, BaseBackoff: time.Second, Lease: time.Minute})
	for range 2 {
		_, err := r.RunOnce(t.Context())
		require.NoError(t, err)
		clk.Advance(time.Minute)
	}
	assert.Equal(t, 2, fixture.disp.count())
	assert.Empty(t, fixture.claimable(t, clk.Now().Add(time.Hour)), "the entry is acknowledged")
	m, err := fixture.store.GetMessage(t.Context(), orgID, id)
	require.NoError(t, err)
	assert.Equal(t, model.RecipientBounced, m.Recipients[0].Status)
	assert.Equal(t, model.RecipientSent, m.Recipients[1].Status, "finished recipients are untouched")
	events, err := fixture.store.ListMessageEvents(t.Context(), orgID, id, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, events.Items, 1)
	assert.Contains(t, events.Items[0].Detail, "2 attempts")
}

type failingOutbox struct{ ports.OutboxStore }

func (failingOutbox) Claim(context.Context, time.Time, time.Duration, int) ([]model.OutboxEntry, error) {
	return nil, errors.New("db down")
}

func (failingOutbox) Ack(context.Context, model.OrgID, model.MessageID) error {
	return errors.New("db down")
}

type failingTx struct{}

func (failingTx) InTenantTx(context.Context, model.OrgID, func(context.Context, ports.Stores) error) error {
	return errors.New("db down")
}

func TestStoreFailures(t *testing.T) {
	t.Parallel()
	clk := clock.NewManual(startTime)
	f := newFixture(t, clk)
	f.deps.Outbox = failingOutbox{}
	_, err := f.relay(t, outbox.Config{}).RunOnce(t.Context())
	require.Error(t, err)

	// Ack, reschedule and give-up failures are logged; the lease retries.
	g := newFixture(t, clk)
	g.enqueue(t, 1)
	g.deps.Outbox = ackFails{g.store}
	_, err = g.relay(t, outbox.Config{}).RunOnce(t.Context())
	require.NoError(t, err)

	k := newFixture(t, clk)
	k.enqueue(t, 1)
	k.disp.fail = model.ErrUnavailable
	k.deps.Outbox = rescheduleFails{k.store}
	_, err = k.relay(t, outbox.Config{}).RunOnce(t.Context())
	require.NoError(t, err)
	assert.Len(t, k.claimable(t, clk.Now().Add(outbox.DefaultLease)), 1, "the lease still retries it")

	h := newFixture(t, clk)
	h.enqueue(t, 1)
	h.disp.fail = model.ErrUnavailable
	h.deps.Transactor = failingTx{}
	_, err = h.relay(t, outbox.Config{}).RunOnce(t.Context())
	require.NoError(t, err)
	_, err = h.relay(t, outbox.Config{MaxAttempts: 1}).RunOnce(t.Context())
	require.NoError(t, err)
}

type ackFails struct{ ports.OutboxStore }

func (ackFails) Ack(context.Context, model.OrgID, model.MessageID) error {
	return errors.New("db down")
}

func TestRunLoop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newFixture(t, clock.Real{})
		r := fixture.relay(t, outbox.Config{PollInterval: time.Minute, BatchSize: 2, Concurrency: 2})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		synctest.Wait()
		assert.Zero(t, fixture.disp.count())

		fixture.enqueue(t, 1)
		r.Wake()
		r.Wake() // never blocks
		synctest.Wait()
		assert.Equal(t, 1, fixture.disp.count(), "woken before the poll interval")

		// A full batch is followed by an immediate claim.
		for i := 2; i <= 4; i++ {
			fixture.enqueue(t, i)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Equal(t, 4, fixture.disp.count(), "picked up by the poll")

		cancel()
		require.NoError(t, <-done)
	})
}

func TestRunLogsClaimErrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, clock.Real{})
		f.deps.Outbox = failingOutbox{}
		r := f.relay(t, outbox.Config{PollInterval: time.Second})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		time.Sleep(3 * time.Second)
		cancel()
		require.NoError(t, <-done)
	})
}

func TestBoundedConcurrency(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newFixture(t, clock.Real{})
		fixture.disp.hold = time.Second
		for i := range 6 {
			fixture.enqueue(t, i)
		}
		r := fixture.relay(t, outbox.Config{BatchSize: 6, Concurrency: 2})
		total := 0
		for total < 6 {
			n, err := r.RunOnce(t.Context())
			require.NoError(t, err)
			assert.LessOrEqual(t, n, 2, "never claims more than can run at once")
			total += n
		}
		assert.Equal(t, int32(2), fixture.disp.maxSeen.Load())
	})
}

func TestSlowDispatchesStayInsideTheLease(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newFixture(t, clock.Real{})
		fixture.disp.hold = 50 * time.Second // each dispatch uses most of its timeout
		for i := range 16 {
			fixture.enqueue(t, i)
		}
		r := fixture.relay(t, outbox.Config{Lease: 2 * time.Minute, DispatchTimeout: 10 * time.Minute, Concurrency: 4})
		start := time.Now()
		n, err := r.RunOnce(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 4, n, "the batch is capped at the concurrency")
		assert.Less(t, time.Since(start), 2*time.Minute, "every claimed entry finished inside its lease")
		assert.Equal(t, 4, fixture.disp.count())
		assert.Len(t, fixture.claimable(t, time.Now()), 12, "dispatched entries are acknowledged, the rest wait")
	})
}

type staleClaims struct{ ports.OutboxStore }

func (s staleClaims) Claim(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]model.OutboxEntry, error) {
	got, err := s.OutboxStore.Claim(ctx, now, lease, limit)
	for i := range got {
		got[i].LeaseUntil = now.Add(-time.Second)
	}
	return got, err
}

func TestExpiredLeaseIsNotDispatched(t *testing.T) {
	t.Parallel()
	clk := clock.NewManual(startTime)
	f := newFixture(t, clk)
	f.enqueue(t, 1)
	f.deps.Outbox = staleClaims{f.store}
	n, err := f.relay(t, outbox.Config{}).RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Zero(t, f.disp.count(), "another relay may own the entry now")
}

func TestOutcomeMetrics(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	clk := clock.NewManual(startTime)
	f := newFixture(t, clk)
	f.deps.Meter = sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	f.enqueue(t, 1)
	f.enqueue(t, 2)
	f.disp.fail = model.ErrUnavailable
	r := f.relay(t, outbox.Config{MaxAttempts: 2, Lease: time.Minute})
	_, err := r.RunOnce(t.Context())
	require.NoError(t, err)
	clk.Advance(time.Minute)
	f.disp.fail = model.ErrNotFound
	_, err = r.RunOnce(t.Context())
	require.NoError(t, err)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			require.Equal(t, "concord_outbox_dispatches_total", m.Name)
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				v, _ := dp.Attributes.Value("outcome")
				got[v.AsString()] += dp.Value
			}
		}
	}
	assert.Equal(t, map[string]int64{"retry": 2, "gave_up_permanent": 2}, got)
}
