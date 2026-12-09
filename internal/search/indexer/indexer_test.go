package indexer_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/indexer"
	"github.com/meghrazchi/concord/internal/search/memory"
)

// writer records batches and fails as scripted.
type writer struct {
	mu      sync.Mutex
	upserts [][]string // message IDs per call
	deletes [][]string
	fail    func(call int, docs []search.Document) error
	calls   int
	block   chan struct{}
	inner   *memory.Index
}

func newWriter() *writer { return &writer{inner: memory.New()} }

func (w *writer) Upsert(ctx context.Context, docs []search.Document) error {
	if w.block != nil {
		select {
		case <-w.block:
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", search.ErrUnavailable, ctx.Err())
		}
	}
	w.mu.Lock()
	w.calls++
	call := w.calls
	ids := make([]string, len(docs))
	for i := range docs {
		ids[i] = docs[i].MessageID + "/" + docs[i].Subject
	}
	w.upserts = append(w.upserts, ids)
	fail := w.fail
	w.mu.Unlock()
	if fail != nil {
		if err := fail(call, docs); err != nil {
			return err
		}
	}
	return w.inner.Upsert(ctx, docs)
}

func (w *writer) Delete(ctx context.Context, refs []search.Ref) error {
	w.mu.Lock()
	ids := make([]string, len(refs))
	for i, r := range refs {
		ids[i] = r.MessageID
	}
	w.deletes = append(w.deletes, ids)
	w.mu.Unlock()
	return w.inner.Delete(ctx, refs)
}

func (w *writer) batches() (ups, dels [][]string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.upserts), slices.Clone(w.deletes)
}

func doc(id, subject string) search.Document {
	return search.Document{
		Ref:     search.Ref{OrgID: "org", MailboxID: "mbx", MessageID: id},
		Subject: subject, ReceivedAt: time.Unix(1_700_000_000, 0),
	}
}

// start runs an indexer in the bubble and returns a stop function that
// cancels it and waits for Run to return.
func start(t *testing.T, w search.Writer, opts indexer.Options) (*indexer.Indexer, func()) {
	t.Helper()
	ix, err := indexer.New(w, opts)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- ix.Run(ctx) }()
	return ix, func() {
		cancel()
		require.NoError(t, <-done)
	}
}

// submitAll submits upserts concurrently and returns their results.
func submitAll(ctx context.Context, ix *indexer.Indexer, docs ...search.Document) []error {
	errs := make([]error, len(docs))
	var wg sync.WaitGroup
	for i := range docs {
		wg.Go(func() { errs[i] = ix.Upsert(ctx, docs[i]) })
	}
	wg.Wait()
	return errs
}

func TestFlushesFullBatchAtOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWriter()
		ix, stop := start(t, w, indexer.Options{MaxBatch: 3, MaxLatency: time.Hour})
		defer stop()
		begin := time.Now()
		for _, err := range submitAll(t.Context(), ix, doc("a", "1"), doc("b", "1"), doc("c", "1")) {
			require.NoError(t, err)
		}
		assert.Zero(t, time.Since(begin), "a full batch does not wait for the latency bound")
		ups, _ := w.batches()
		require.Len(t, ups, 1)
		assert.Len(t, ups[0], 3)
	})
}

func TestFlushesAfterMaxLatency(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWriter()
		ix, stop := start(t, w, indexer.Options{MaxBatch: 100, MaxLatency: 200 * time.Millisecond})
		defer stop()
		begin := time.Now()
		require.NoError(t, ix.Upsert(t.Context(), doc("a", "1")))
		assert.Equal(t, 200*time.Millisecond, time.Since(begin)) // timing: synctest fake clock
		require.NoError(t, ix.Delete(t.Context(), doc("a", "1").Ref))
		ups, dels := w.batches()
		assert.Equal(t, [][]string{{"a/1"}}, ups)
		assert.Equal(t, [][]string{{"a"}}, dels)
		assert.Zero(t, w.inner.Len())
	})
}

func TestCoalescesOperationsOnOneMessage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		writer := newWriter()
		ix, stop := start(t, writer, indexer.Options{MaxLatency: time.Second})
		defer stop()
		require.NoError(t, writer.inner.Upsert(t.Context(), []search.Document{doc("y", "old")}))
		errs := make(chan error, 4)
		go func() { errs <- ix.Upsert(t.Context(), doc("x", "v1")) }()
		synctest.Wait()
		go func() { errs <- ix.Upsert(t.Context(), doc("x", "v2")) }()
		synctest.Wait()
		go func() { errs <- ix.Upsert(t.Context(), doc("y", "new")) }()
		synctest.Wait()
		go func() { errs <- ix.Delete(t.Context(), doc("y", "").Ref) }()
		for range 4 {
			require.NoError(t, <-errs)
		}
		ups, dels := writer.batches()
		assert.Equal(t, [][]string{{"x/v2"}}, ups, "the last write of a message wins")
		assert.Equal(t, [][]string{{"y"}}, dels)
		assert.Equal(t, 1, writer.inner.Len())
	})
}

func TestRetriesTransientErrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		writer := newWriter()
		writer.fail = func(call int, _ []search.Document) error {
			if call <= 2 {
				return fmt.Errorf("%w: down", search.ErrUnavailable)
			}
			return nil
		}
		reader := sdkmetric.NewManualReader()
		ix, stop := start(t, writer, indexer.Options{
			MaxLatency: time.Millisecond, BaseBackoff: 100 * time.Millisecond,
			MeterProvider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
		})
		defer stop()
		require.NoError(t, ix.Upsert(t.Context(), doc("a", "1")))
		ups, _ := writer.batches()
		assert.Len(t, ups, 3, "the same batch is tried again")
		assert.Equal(t, 1, writer.inner.Len())

		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(t.Context(), &rm))
		got := map[string]int64{}
		for _, sm := range rm.ScopeMetrics {
			for _, recorded := range sm.Metrics {
				switch data := recorded.Data.(type) {
				case metricdata.Sum[int64]:
					for _, dp := range data.DataPoints {
						got[recorded.Name] += dp.Value
					}
				case metricdata.Histogram[int64]:
					for _, dp := range data.DataPoints {
						got[recorded.Name] += int64(dp.Count)
					}
				case metricdata.Histogram[float64]:
					for _, dp := range data.DataPoints {
						got[recorded.Name] += int64(dp.Count)
					}
				case metricdata.Gauge[int64]:
					for _, dp := range data.DataPoints {
						got[recorded.Name] += dp.Value
					}
				}
			}
		}
		assert.Equal(t, map[string]int64{
			"concord_search_index_retries_total":          2,
			"concord_search_index_flushes_total":          1,
			"concord_search_index_batch_operations":       1,
			"concord_search_index_flush_duration_seconds": 1,
			"concord_search_index_queue_depth":            0,
		}, got)
	})
}

func TestGivesUpAfterMaxAttempts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWriter()
		w.fail = func(int, []search.Document) error { return search.ErrUnavailable }
		ix, stop := start(t, w, indexer.Options{MaxLatency: time.Millisecond, MaxAttempts: 3, BaseBackoff: time.Second, MaxBackoff: 2 * time.Second})
		defer stop()
		require.ErrorIs(t, ix.Upsert(t.Context(), doc("a", "1")), search.ErrUnavailable)
		ups, _ := w.batches()
		assert.Len(t, ups, 3)
	})
}

func TestPermanentErrorIsNotRetried(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWriter()
		w.fail = func(int, []search.Document) error { return search.ErrRejected }
		ix, stop := start(t, w, indexer.Options{MaxLatency: time.Millisecond})
		defer stop()
		require.ErrorIs(t, ix.Upsert(t.Context(), doc("a", "1")), search.ErrRejected)
		ups, _ := w.batches()
		assert.Len(t, ups, 1)
	})
}

func TestInvalidDocumentDoesNotFailItsBatch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		writer := newWriter()
		writer.fail = func(_ int, docs []search.Document) error {
			for i := range docs {
				if docs[i].MessageID == "bad" {
					return search.ErrInvalidDocument
				}
			}
			return nil
		}
		ix, stop := start(t, writer, indexer.Options{MaxBatch: 3, MaxLatency: time.Hour})
		defer stop()
		errs := submitAll(t.Context(), ix, doc("a", "1"), doc("bad", "1"), doc("c", "1"))
		require.NoError(t, errs[0])
		require.ErrorIs(t, errs[1], search.ErrInvalidDocument)
		require.NoError(t, errs[2])
		assert.Equal(t, 2, writer.inner.Len())
	})
}

func TestBackpressure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		writer := newWriter()
		writer.block = make(chan struct{})
		ix, stop := start(t, writer, indexer.Options{MaxBatch: 1, QueueSize: 1, MaxLatency: time.Millisecond})
		first := make(chan error, 2)
		go func() { first <- ix.Upsert(t.Context(), doc("a", "1")) }() // being written (blocked)
		synctest.Wait()
		go func() { first <- ix.Upsert(t.Context(), doc("b", "1")) }() // fills the queue
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err := ix.Upsert(ctx, doc("c", "1"))
		require.ErrorIs(t, err, context.DeadlineExceeded, "a full queue blocks the submitter until its deadline")
		assert.Contains(t, err.Error(), "queue full")
		close(writer.block)
		require.NoError(t, <-first)
		require.NoError(t, <-first)
		stop()
	})
}

func TestCallerDeadlineWhileWaiting(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWriter()
		ix, stop := start(t, w, indexer.Options{MaxLatency: time.Minute})
		defer stop()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		require.ErrorIs(t, ix.Upsert(ctx, doc("a", "1")), context.DeadlineExceeded)
		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Equal(t, 1, w.inner.Len(), "a submitted operation is applied even if its caller gave up")
	})
}

func TestStopDrainsAndRefuses(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWriter()
		ix, stop := start(t, w, indexer.Options{MaxLatency: time.Hour})
		errs := make(chan error, 2)
		go func() { errs <- ix.Upsert(t.Context(), doc("a", "1")) }()
		go func() { errs <- ix.Delete(t.Context(), doc("zz", "").Ref) }()
		synctest.Wait()
		stop()
		require.NoError(t, <-errs)
		require.NoError(t, <-errs)
		assert.Equal(t, 1, w.inner.Len(), "queued operations are flushed on stop")
		require.ErrorIs(t, ix.Upsert(t.Context(), doc("b", "1")), indexer.ErrClosed)
		require.EqualError(t, ix.Run(t.Context()), "indexer: Run called twice")
	})
}

func TestRefusesInvalidInput(t *testing.T) {
	t.Parallel()
	ix, err := indexer.New(newWriter(), indexer.Options{})
	require.NoError(t, err)
	require.ErrorIs(t, ix.Upsert(t.Context(), search.Document{}), search.ErrInvalidDocument)
	require.ErrorIs(t, ix.Delete(t.Context(), search.Ref{}), search.ErrInvalidDocument)
	for _, n := range []int{-1, indexer.MaxMaxBatch + 1} {
		_, err := indexer.New(newWriter(), indexer.Options{MaxBatch: n})
		require.Error(t, err)
	}
}
