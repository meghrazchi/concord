package retention_test

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	blobmemory "github.com/meghrazchi/concord/internal/core/blob/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/retention"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var now = time.Date(2026, 12, 6, 15, 4, 5, 0, time.UTC)

const day = 24 * time.Hour

type fixture struct {
	store *memory.Store
	blobs *blobmemory.Store
	clock *clock.Manual
	org   model.OrgID
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{store: memory.New(), blobs: blobmemory.New(), clock: clock.NewManual(now)}
	f.org = model.NewOrgID(uuid7(t))
	require.NoError(t, f.store.CreateOrganization(t.Context(), model.Organization{
		ID: f.org, Slug: string(f.org), Name: "Org", TrustTier: model.TrustVerified, CreatedAt: now.Add(-365 * day),
	}))
	return f
}

func uuid7(t *testing.T) model.UUID {
	t.Helper()
	u, err := model.NewUUIDv7(now, rand.Reader)
	require.NoError(t, err)
	return u
}

// send stores a message created age ago with a body and one recipient in
// status.
func (f *fixture) send(t *testing.T, stream model.Stream, age time.Duration, status model.RecipientStatus) model.Message {
	t.Helper()
	ctx := t.Context()
	id := model.NewMessageID(uuid7(t))
	m := model.Message{
		ID: id, OrgID: f.org, Stream: stream, From: "a@acme.example", BlobKey: "mime/" + string(id) + ".eml",
		Recipients: []model.Recipient{{Email: "r@example.org", Type: model.RecipientTo, Status: status}},
		CreatedAt:  now.Add(-age),
	}
	_, err := f.blobs.Put(ctx, f.org, m.BlobKey, strings.NewReader("Subject: hi\r\n\r\nbody\r\n"), 1<<20)
	require.NoError(t, err)
	require.NoError(t, f.store.CreateMessage(ctx, f.org, m))
	return m
}

// purged reports whether m's body is gone from the blob store and the
// ledger.
func (f *fixture) purged(t *testing.T, m model.Message) bool {
	t.Helper()
	got, err := f.store.GetMessage(t.Context(), f.org, m.ID)
	require.NoError(t, err)
	_, berr := f.blobs.Get(t.Context(), f.org, m.BlobKey)
	if got.BlobKey == "" {
		require.ErrorIs(t, berr, model.ErrNotFound, "a marked body is deleted")
		assert.Equal(t, now, got.BodyPurgedAt)
		return true
	}
	require.NoError(t, berr, "an unmarked body is kept")
	return false
}

func (f *fixture) purger(t *testing.T, d retention.Deps, cfg retention.Config) *retention.Purger {
	t.Helper()
	if d.Retention == nil {
		d.Retention = f.store
	}
	if d.Blobs == nil {
		d.Blobs = f.blobs
	}
	d.Clock = f.clock
	p, err := retention.New(d, cfg)
	require.NoError(t, err)
	return p
}

func TestConfig(t *testing.T) {
	t.Parallel()
	cfg := retention.Config{}.WithDefaults()
	assert.Equal(t, retention.DefaultInterval, cfg.Interval)
	assert.Equal(t, retention.DefaultBatchSize, cfg.BatchSize)
	require.NoError(t, cfg.Validate())
	for name, bad := range map[string]retention.Config{
		"short interval":    {Interval: time.Millisecond, BatchSize: 1},
		"negative batch":    {Interval: time.Second, BatchSize: -1},
		"batch above max":   {Interval: time.Second, BatchSize: ports.MaxPurgeBatch + 1},
		"negative interval": {Interval: -time.Minute, BatchSize: 1},
	} {
		require.ErrorIs(t, bad.Validate(), model.ErrInvalid, name)
	}
	_, err := retention.New(retention.Deps{}, retention.Config{})
	require.Error(t, err, "dependencies are required")
	f := newFixture(t)
	_, err = retention.New(retention.Deps{Retention: f.store, Blobs: f.blobs, Clock: f.clock}, retention.Config{BatchSize: -1})
	require.ErrorIs(t, err, model.ErrInvalid)
	p := f.purger(t, retention.Deps{}, retention.Config{Interval: time.Minute})
	assert.Equal(t, retention.Config{Interval: time.Minute, BatchSize: retention.DefaultBatchSize}, p.Config())
}

func TestRunOncePurgesDueBodiesOnly(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	due := fixture.send(t, model.StreamTransactional, 31*day, model.RecipientDelivered)
	fresh := fixture.send(t, model.StreamTransactional, 29*day, model.RecipientDelivered)
	waiting := fixture.send(t, model.StreamTransactional, 60*day, model.RecipientDeferred)
	ceiling := fixture.send(t, model.StreamTransactional, 90*day, model.RecipientQueued)
	mktFresh := fixture.send(t, model.StreamMarketing, 60*day, model.RecipientDelivered)
	mktDue := fixture.send(t, model.StreamMarketing, 91*day, model.RecipientDelivered)

	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	purger := fixture.purger(t, retention.Deps{Meter: meter}, retention.Config{})
	result, err := purger.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, retention.Result{Listed: 3, Purged: 3}, result)
	assert.True(t, fixture.purged(t, due))
	assert.True(t, fixture.purged(t, ceiling), "the 90-day ceiling applies to waiting messages")
	assert.True(t, fixture.purged(t, mktDue))
	assert.False(t, fixture.purged(t, fresh))
	assert.False(t, fixture.purged(t, waiting))
	assert.False(t, fixture.purged(t, mktFresh))

	result, err = purger.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, retention.Result{}, result, "a second pass finds nothing")

	sums := collectSums(t, reader)
	assert.Equal(t, map[string]int64{"transactional": 2, "marketing": 1}, sums["concord_body_purge_total"])
	assert.Empty(t, sums["concord_body_purge_failures_total"])
}

// collectSums returns the counters by name and stream attribute, and
// checks that no data point carries an organization label.
func collectSums(t *testing.T, reader *sdkmetric.ManualReader) map[string]map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	sums := map[string]map[string]int64{}
	histograms := 0
	for _, sm := range rm.ScopeMetrics {
		for _, recorded := range sm.Metrics {
			if h, ok := recorded.Data.(metricdata.Histogram[float64]); ok && recorded.Name == "concord_body_purge_duration_seconds" {
				for _, dp := range h.DataPoints {
					histograms += int(dp.Count)
				}
			}
			s, ok := recorded.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range s.DataPoints {
				stream, _ := dp.Attributes.Value("stream")
				if sums[recorded.Name] == nil {
					sums[recorded.Name] = map[string]int64{}
				}
				sums[recorded.Name][stream.AsString()] += dp.Value
				for _, kv := range dp.Attributes.ToSlice() {
					assert.NotEqual(t, "org_id", string(kv.Key), "%s: no organization label", recorded.Name)
				}
			}
		}
	}
	assert.Positive(t, histograms, "every pass records its duration")
	return sums
}

func TestPerOrganizationRetention(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	require.NoError(t, f.store.SetTxBodyPurgeDays(t.Context(), f.org, 0))
	m := f.send(t, model.StreamTransactional, 0, model.RecipientDelivered)
	r, err := f.purger(t, retention.Deps{}, retention.Config{}).RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, r.Purged)
	assert.True(t, f.purged(t, m), "0 days purges as soon as delivery settled")
}

// flakyBlobs fails Delete for the keys in fail; ErrNotFound for the keys in
// missing.
type flakyBlobs struct {
	ports.BlobStore
	mu      sync.Mutex
	fail    map[string]bool
	deletes []string
}

func (b *flakyBlobs) Delete(ctx context.Context, orgID model.OrgID, key string) error {
	b.mu.Lock()
	b.deletes = append(b.deletes, key)
	fail := b.fail[key]
	b.mu.Unlock()
	if fail {
		return model.ErrUnavailable
	}
	return b.BlobStore.Delete(ctx, orgID, key)
}

func TestOneFailureDoesNotStopTheBatch(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	bad := fixture.send(t, model.StreamTransactional, 40*day, model.RecipientDelivered)
	good := fixture.send(t, model.StreamTransactional, 35*day, model.RecipientDelivered)
	blobs := &flakyBlobs{BlobStore: fixture.blobs, fail: map[string]bool{bad.BlobKey: true}}
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	p := fixture.purger(t, retention.Deps{Blobs: blobs, Meter: meter}, retention.Config{})
	r, err := p.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, retention.Result{Listed: 2, Purged: 1, Failed: 1}, r)
	assert.False(t, fixture.purged(t, bad), "a failed delete keeps the message pointing at its body")
	assert.True(t, fixture.purged(t, good))
	assert.Equal(t, map[string]int64{"": 1}, collectSums(t, reader)["concord_body_purge_failures_total"])

	blobs.fail = nil
	r, err = p.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, retention.Result{Listed: 1, Purged: 1}, r, "the next pass finishes it")
	assert.True(t, fixture.purged(t, bad))
}

func TestCrashBetweenDeleteAndMarkIsFinishedNextPass(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m := f.send(t, model.StreamTransactional, 31*day, model.RecipientDelivered)
	// The previous pass deleted the body and stopped before marking it.
	require.NoError(t, f.blobs.Delete(t.Context(), f.org, m.BlobKey))
	r, err := f.purger(t, retention.Deps{}, retention.Config{}).RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, retention.Result{Listed: 1, Purged: 1}, r, "a missing body counts as deleted")
	assert.True(t, f.purged(t, m))
}

// failingRetention fails the listing or the marking.
type failingRetention struct {
	ports.RetentionStore
	listErr, markErr error
}

func (s failingRetention) ListPurgeableBodies(ctx context.Context, now time.Time, limit int) ([]model.PurgeCandidate, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.RetentionStore.ListPurgeableBodies(ctx, now, limit)
}

func (s failingRetention) MarkBodyPurged(context.Context, model.OrgID, model.MessageID, string, time.Time) error {
	return s.markErr
}

func TestStoreFailures(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	sent := fixture.send(t, model.StreamTransactional, 31*day, model.RecipientDelivered)

	purger := fixture.purger(t, retention.Deps{Retention: failingRetention{RetentionStore: fixture.store, listErr: model.ErrUnavailable}}, retention.Config{})
	_, err := purger.RunOnce(t.Context())
	require.ErrorIs(t, err, model.ErrUnavailable)

	purger = fixture.purger(t, retention.Deps{Retention: failingRetention{RetentionStore: fixture.store, markErr: model.ErrUnavailable}}, retention.Config{})
	result, err := purger.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, retention.Result{Listed: 1, Failed: 1}, result)
	_, err = fixture.blobs.Get(t.Context(), fixture.org, sent.BlobKey)
	require.ErrorIs(t, err, model.ErrNotFound, "the body is deleted first")

	purger = fixture.purger(t, retention.Deps{Retention: failingRetention{RetentionStore: fixture.store, markErr: model.ErrNotFound}}, retention.Config{})
	result, err = purger.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, retention.Result{Listed: 1, Purged: 1}, result, "a message deleted meanwhile needs no mark")

	result, err = fixture.purger(t, retention.Deps{}, retention.Config{}).RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, retention.Result{Listed: 1, Purged: 1}, result)
	assert.True(t, fixture.purged(t, sent))
}

func TestRunOnceStopsWhenCanceled(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m := f.send(t, model.StreamTransactional, 31*day, model.RecipientDelivered)
	ctx, cancel := context.WithCancel(t.Context())
	blobs := &cancelingBlobs{BlobStore: f.blobs, cancel: cancel}
	f.send(t, model.StreamTransactional, 30*day, model.RecipientDelivered)
	r, err := f.purger(t, retention.Deps{Blobs: blobs}, retention.Config{}).RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, retention.Result{Listed: 2, Purged: 1}, r, "the pass stops after the body in flight")
	assert.True(t, f.purged(t, m))
}

// cancelingBlobs cancels the pass on the first delete.
type cancelingBlobs struct {
	ports.BlobStore
	cancel context.CancelFunc
}

func (b *cancelingBlobs) Delete(ctx context.Context, orgID model.OrgID, key string) error {
	b.cancel()
	return b.BlobStore.Delete(context.WithoutCancel(ctx), orgID, key)
}

// countingRetention counts listings and fails the first one.
type countingRetention struct {
	ports.RetentionStore
	passes atomic.Int64
}

func (c *countingRetention) ListPurgeableBodies(ctx context.Context, now time.Time, limit int) ([]model.PurgeCandidate, error) {
	if c.passes.Add(1) == 1 {
		return nil, errors.New("boom")
	}
	return c.RetentionStore.ListPurgeableBodies(ctx, now, limit)
}

func TestRunDrainsBacklogThenWaits(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newFixture(t)
		for range 5 {
			fixture.send(t, model.StreamTransactional, 40*day, model.RecipientDelivered)
		}
		store := &countingRetention{RetentionStore: fixture.store}
		p := fixture.purger(t, retention.Deps{Retention: store}, retention.Config{Interval: time.Minute, BatchSize: 2})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- p.Run(ctx) }()
		synctest.Wait()
		assert.Equal(t, int64(1), store.passes.Load(), "the failed pass waits for the interval")
		time.Sleep(time.Minute)
		synctest.Wait()
		// 5 bodies in batches of 2: full, full, then a short pass.
		assert.Equal(t, int64(4), store.passes.Load())
		left, err := fixture.store.ListPurgeableBodies(t.Context(), now, 10)
		require.NoError(t, err)
		assert.Empty(t, left)
		cancel()
		require.NoError(t, <-done)
	})
}

func TestRunWaitsWhenAFullBatchMakesNoProgress(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		m := f.send(t, model.StreamTransactional, 40*day, model.RecipientDelivered)
		blobs := &flakyBlobs{BlobStore: f.blobs, fail: map[string]bool{m.BlobKey: true}}
		p := f.purger(t, retention.Deps{Blobs: blobs}, retention.Config{Interval: time.Minute, BatchSize: 1})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- p.Run(ctx) }()
		synctest.Wait()
		blobs.mu.Lock()
		assert.Len(t, blobs.deletes, 1, "a batch that failed entirely does not spin")
		blobs.mu.Unlock()
		cancel()
		require.NoError(t, <-done)
	})
}
