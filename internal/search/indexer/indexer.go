// Package indexer feeds a search.Writer in micro-batches (docs/INBOX.md §7:
// messages are searchable about one second after delivery).
//
// Callers (the inbound hook consumer, the reindexer) submit one document or
// deletion at a time and block until the batch holding it is durably
// applied, so they acknowledge their own input only after indexing (at
// least once). A batch is flushed when it reaches MaxBatch operations or
// MaxLatency after its first one. Operations on the same message within a
// batch are coalesced (the last wins). Transient backend failures are
// retried with capped exponential backoff; writes are idempotent (document
// IDs derive from the message reference), so a retry never duplicates. The
// submission queue is bounded: when the backend is slow, submitters block
// (backpressure) instead of the process buffering without limit.
package indexer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/search"
)

// ErrClosed is returned for operations submitted to a stopped indexer.
var ErrClosed = errors.New("indexer: stopped")

// Defaults and bounds of Options.
const (
	DefaultMaxBatch     = 500
	MaxMaxBatch         = 10_000
	DefaultMaxLatency   = 250 * time.Millisecond
	DefaultQueueSize    = 4096
	DefaultMaxAttempts  = 5
	DefaultBaseBackoff  = 100 * time.Millisecond
	DefaultMaxBackoff   = 5 * time.Second
	DefaultDrainTimeout = 10 * time.Second
)

// Options configure an Indexer; zero values take the defaults.
type Options struct {
	// MaxBatch is the most operations per batch (1..MaxMaxBatch).
	MaxBatch int
	// MaxLatency is how long the first operation of a batch waits for
	// others.
	MaxLatency time.Duration
	// QueueSize bounds the operations waiting to join a batch.
	QueueSize int
	// MaxAttempts bounds the tries of a batch on transient errors.
	MaxAttempts int
	// BaseBackoff and MaxBackoff bound the wait between tries.
	BaseBackoff, MaxBackoff time.Duration
	// DrainTimeout bounds the final flush when Run stops.
	DrainTimeout  time.Duration
	MeterProvider metric.MeterProvider
	Logger        *slog.Logger
}

func (o *Options) defaults() error {
	switch {
	case o.MaxBatch == 0:
		o.MaxBatch = DefaultMaxBatch
	case o.MaxBatch < 1 || o.MaxBatch > MaxMaxBatch:
		return fmt.Errorf("indexer: MaxBatch must be 1..%d", MaxMaxBatch)
	}
	if o.MaxLatency <= 0 {
		o.MaxLatency = DefaultMaxLatency
	}
	if o.QueueSize <= 0 {
		o.QueueSize = DefaultQueueSize
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = DefaultMaxAttempts
	}
	if o.BaseBackoff <= 0 {
		o.BaseBackoff = DefaultBaseBackoff
	}
	if o.MaxBackoff < o.BaseBackoff {
		o.MaxBackoff = max(DefaultMaxBackoff, o.BaseBackoff)
	}
	if o.DrainTimeout <= 0 {
		o.DrainTimeout = DefaultDrainTimeout
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.MeterProvider == nil {
		o.MeterProvider = noop.NewMeterProvider()
	}
	return nil
}

// Indexer batches writes to a search.Writer. Run must be running for
// submissions to complete.
type Indexer struct {
	w        search.Writer
	opts     Options
	in       chan *op
	stopping chan struct{}
	finished chan struct{}
	started  atomic.Bool
	queued   atomic.Int64

	batchSize metric.Int64Histogram
	duration  metric.Float64Histogram
	flushes   metric.Int64Counter
	retries   metric.Int64Counter
}

type op struct {
	id     string
	doc    search.Document
	ref    search.Ref
	delete bool
	result chan error
}

// New returns an Indexer writing to w.
func New(w search.Writer, opts Options) (*Indexer, error) {
	if err := opts.defaults(); err != nil {
		return nil, err
	}
	indexer := &Indexer{
		w: w, opts: opts,
		in:       make(chan *op, opts.QueueSize),
		stopping: make(chan struct{}),
		finished: make(chan struct{}),
	}
	meter := opts.MeterProvider.Meter("github.com/meghrazchi/concord/internal/search/indexer")
	var err error
	if indexer.batchSize, err = meter.Int64Histogram("concord_search_index_batch_operations",
		metric.WithDescription("Operations (upserts and deletions) per flushed batch."),
		metric.WithExplicitBucketBoundaries(1, 5, 10, 50, 100, 250, 500, 1000, 2500, 5000, 10000)); err != nil {
		indexer.batchSize = noop.Int64Histogram{}
	}
	if indexer.duration, err = meter.Float64Histogram("concord_search_index_flush_duration_seconds",
		metric.WithDescription("Time to apply one batch, retries included."), metric.WithUnit("s")); err != nil {
		indexer.duration = noop.Float64Histogram{}
	}
	if indexer.flushes, err = meter.Int64Counter("concord_search_index_flushes_total",
		metric.WithDescription("Flushed batches by operation and outcome (ok, failed).")); err != nil {
		indexer.flushes = noop.Int64Counter{}
	}
	if indexer.retries, err = meter.Int64Counter("concord_search_index_retries_total",
		metric.WithDescription("Retries of a batch after a transient backend error.")); err != nil {
		indexer.retries = noop.Int64Counter{}
	}
	if _, err = meter.Int64ObservableGauge("concord_search_index_queue_depth",
		metric.WithDescription("Operations submitted and not yet applied."),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(indexer.queued.Load())
			return nil
		})); err != nil {
		opts.Logger.Warn("search indexer queue gauge unavailable", "error", err)
	}
	return indexer, nil
}

// Upsert indexes a document and returns once it is applied. An invalid
// document is refused at once (search.ErrInvalidDocument).
func (ix *Indexer) Upsert(ctx context.Context, d search.Document) error {
	n, err := search.NormalizeDocument(d)
	if err != nil {
		return fmt.Errorf("indexer: %w", err)
	}
	return ix.submit(ctx, &op{id: n.ID(), doc: n, ref: n.Ref, result: make(chan error, 1)})
}

// Delete removes a message from the index and returns once it is applied.
func (ix *Indexer) Delete(ctx context.Context, r search.Ref) error {
	if err := r.Validate(); err != nil {
		return fmt.Errorf("indexer: %w", err)
	}
	return ix.submit(ctx, &op{id: r.ID(), ref: r, delete: true, result: make(chan error, 1)})
}

func (ix *Indexer) submit(ctx context.Context, operation *op) error {
	select {
	case <-ix.stopping:
		return ErrClosed
	default:
	}
	select {
	case ix.in <- operation:
		ix.queued.Add(1)
	case <-ix.stopping:
		return ErrClosed
	case <-ctx.Done():
		return fmt.Errorf("indexer: queue full: %w", ctx.Err())
	}
	select {
	case err := <-operation.result:
		return err
	case <-ix.finished:
		select {
		case err := <-operation.result:
			return err
		default:
			return ErrClosed
		}
	case <-ctx.Done():
		// The operation stays queued and is applied anyway; it is
		// idempotent, so the caller may submit it again.
		return fmt.Errorf("indexer: %w", ctx.Err())
	}
}

// batch coalesces operations per document ID.
type batch struct {
	ops     map[string]*op
	waiters map[string][]*op
	order   []string
}

func newBatch() *batch { return &batch{ops: map[string]*op{}, waiters: map[string][]*op{}} }

func (b *batch) add(o *op) {
	if _, ok := b.ops[o.id]; !ok {
		b.order = append(b.order, o.id)
	}
	b.ops[o.id] = o
	b.waiters[o.id] = append(b.waiters[o.id], o)
}

func (b *batch) waiting() int {
	n := 0
	for _, w := range b.waiters {
		n += len(w)
	}
	return n
}

// Run applies batches until ctx is canceled, then stops accepting
// operations, flushes what was queued (within DrainTimeout) and returns.
// It may be called once.
func (ix *Indexer) Run(ctx context.Context) error {
	if !ix.started.CompareAndSwap(false, true) {
		return errors.New("indexer: Run called twice")
	}
	defer close(ix.finished)
	pending := newBatch()
	var timer *time.Timer
	var deadline <-chan time.Time
	stopTimer := func() {
		if timer != nil {
			timer.Stop()
			timer, deadline = nil, nil
		}
	}
	flush := func() {
		stopTimer()
		if len(pending.order) > 0 {
			ix.flush(ctx, pending)
			pending = newBatch()
		}
	}
	for {
		select {
		case <-ctx.Done():
			stopTimer()
			ix.drain(ctx, pending)
			return nil
		case o := <-ix.in:
			pending.add(o)
			if timer == nil {
				timer = time.NewTimer(ix.opts.MaxLatency)
				deadline = timer.C
			}
			if len(pending.order) >= ix.opts.MaxBatch {
				flush()
			}
		case <-deadline:
			timer, deadline = nil, nil
			flush()
		}
	}
}

// drain stops accepting operations, adds what is queued to b and applies
// it within DrainTimeout.
func (ix *Indexer) drain(ctx context.Context, b *batch) {
	close(ix.stopping)
	// Only Run receives, so a non-empty queue never blocks here.
	for len(ix.in) > 0 {
		b.add(<-ix.in)
	}
	if len(b.order) > 0 {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ix.opts.DrainTimeout)
		defer cancel()
		ix.flush(dctx, b)
	}
}

// flush applies a batch and answers every waiter.
func (ix *Indexer) flush(ctx context.Context, pending *batch) {
	start := time.Now()
	var docs []search.Document
	var docIDs, refIDs []string
	var refs []search.Ref
	for _, id := range pending.order {
		o := pending.ops[id]
		if o.delete {
			refs = append(refs, o.ref)
			refIDs = append(refIDs, id)
		} else {
			docs = append(docs, o.doc)
			docIDs = append(docIDs, id)
		}
	}
	ix.batchSize.Record(ctx, int64(len(pending.order)))
	results := map[string]error{}
	if len(docs) > 0 {
		for id, err := range ix.applyUpserts(ctx, docs, docIDs) {
			results[id] = err
		}
	}
	if len(refs) > 0 {
		err := ix.retry(ctx, "delete", func(ctx context.Context) error { return ix.w.Delete(ctx, refs) })
		for _, id := range refIDs {
			results[id] = err
		}
	}
	ix.duration.Record(ctx, time.Since(start).Seconds())
	ix.queued.Add(-int64(pending.waiting()))
	for id, ws := range pending.waiters {
		for _, w := range ws {
			w.result <- results[id]
		}
	}
}

// applyUpserts writes the documents; when the backend refuses the batch
// as invalid, each document is retried alone so one bad document cannot
// fail its neighbors.
func (ix *Indexer) applyUpserts(ctx context.Context, docs []search.Document, ids []string) map[string]error {
	out := make(map[string]error, len(docs))
	err := ix.retry(ctx, "upsert", func(ctx context.Context) error { return ix.w.Upsert(ctx, docs) })
	if errors.Is(err, search.ErrInvalidDocument) && len(docs) > 1 {
		for i := range docs {
			one := docs[i : i+1]
			out[ids[i]] = ix.retry(ctx, "upsert", func(ctx context.Context) error {
				return ix.w.Upsert(ctx, one)
			})
		}
		return out
	}
	for _, id := range ids {
		out[id] = err
	}
	return out
}

// retry runs fn until it succeeds, fails permanently, or MaxAttempts
// transient failures (search.ErrUnavailable) have passed.
func (ix *Indexer) retry(ctx context.Context, name string, fn func(context.Context) error) error {
	attrOp := attribute.String("op", name)
	backoff := ix.opts.BaseBackoff
	for attempt := 1; ; attempt++ {
		err := fn(ctx)
		if err == nil {
			ix.flushes.Add(ctx, 1, metric.WithAttributes(attrOp, attribute.String("outcome", "ok")))
			return nil
		}
		if !errors.Is(err, search.ErrUnavailable) || attempt >= ix.opts.MaxAttempts {
			ix.flushes.Add(ctx, 1, metric.WithAttributes(attrOp, attribute.String("outcome", "failed")))
			ix.opts.Logger.ErrorContext(ctx, "search index batch failed", "op", name, "attempts", attempt, "error", err)
			return err
		}
		ix.retries.Add(ctx, 1, metric.WithAttributes(attrOp))
		// Jitter (0.5 to 1.5 times the backoff) keeps replicas that failed
		// together from retrying in step.
		wait := time.Duration(rand.Int64N(int64(backoff))) + backoff/2 //nolint:gosec // jitter, not security
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			ix.flushes.Add(ctx, 1, metric.WithAttributes(attrOp, attribute.String("outcome", "failed")))
			return fmt.Errorf("%w (retry abandoned: %w)", err, ctx.Err())
		case <-t.C:
		}
		backoff = min(backoff*2, ix.opts.MaxBackoff)
	}
}
