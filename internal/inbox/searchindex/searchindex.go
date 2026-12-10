// Package searchindex feeds the mail search index from concord-inbox
// (docs/INBOX.md section 7) without ever putting delivery at risk.
//
// The MTA hook calls Feeder.Enqueue for each message delivered to a
// mailbox. Enqueue never blocks and never fails: the document goes into a
// bounded queue, a few workers hand it to the micro-batching indexer
// (internal/search/indexer, which retries transient backend errors with
// backoff), and a document that cannot be queued or that the backend
// finally refuses is logged and counted, never returned to the caller. A
// message that was not indexed is still delivered; it can be indexed again
// from the mailbox (writes are idempotent).
//
// Nothing logged here carries an address, a subject or text: only counts,
// outcomes and the error class.
package searchindex

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/search"
)

// Defaults of Options.
const (
	DefaultQueueSize = 1024
	DefaultWorkers   = 4
	DefaultTimeout   = 30 * time.Second
)

// Outcomes of concord_inbox_search_documents_total: a closed set.
const (
	// OutcomeIndexed: the backend applied the document.
	OutcomeIndexed = "indexed"
	// OutcomeDropped: the queue was full; the document was not indexed.
	OutcomeDropped = "dropped"
	// OutcomeFailed: the backend refused the document or stayed unavailable
	// through every retry.
	OutcomeFailed = "failed"
)

// Writer indexes one document and returns once it is applied; it is the
// part of *indexer.Indexer the feeder uses.
type Writer interface {
	Upsert(ctx context.Context, document search.Document) error
}

// Options configure a Feeder; zero values take the defaults.
type Options struct {
	// Writer indexes the documents (required).
	Writer Writer
	// QueueSize bounds the documents waiting for a worker.
	QueueSize int
	// Workers is the number of concurrent submissions to the indexer; more
	// workers fill its batches faster.
	Workers int
	// Timeout bounds one submission, including the indexer's retries.
	Timeout time.Duration
	// Meter records the outcome counter (nil records nothing).
	Meter  metric.Meter
	Logger *slog.Logger
}

// Feeder queues documents for the indexer. Run must be running for
// queued documents to be indexed.
type Feeder struct {
	writer  Writer
	queue   chan search.Document
	workers int
	timeout time.Duration
	logger  *slog.Logger
	results metric.Int64Counter
}

// New returns a Feeder.
func New(opts Options) (*Feeder, error) {
	if opts.Writer == nil {
		return nil, errors.New("searchindex: Writer is required")
	}
	if opts.QueueSize <= 0 {
		opts.QueueSize = DefaultQueueSize
	}
	if opts.Workers <= 0 {
		opts.Workers = DefaultWorkers
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultTimeout
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Meter == nil {
		opts.Meter = noop.NewMeterProvider().Meter("searchindex")
	}
	results, err := opts.Meter.Int64Counter("concord_inbox_search_documents_total",
		metric.WithDescription("Delivered messages handed to the search index, by outcome (indexed, dropped, failed)."))
	if err != nil {
		return nil, err //nolint:wrapcheck // the instrument error names itself
	}
	return &Feeder{
		writer: opts.Writer, queue: make(chan search.Document, opts.QueueSize), workers: opts.Workers,
		timeout: opts.Timeout, logger: opts.Logger, results: results,
	}, nil
}

// Enqueue queues a document for indexing. It never blocks and never
// fails: a full queue drops the document (counted and logged).
func (f *Feeder) Enqueue(ctx context.Context, document search.Document) {
	select {
	case f.queue <- document:
	default:
		f.results.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", OutcomeDropped)))
		f.logger.WarnContext(ctx, "search index queue full; the message is delivered but not indexed", "queue_size", cap(f.queue))
	}
}

// Run indexes queued documents until ctx is canceled, then indexes what is
// still queued and returns.
func (f *Feeder) Run(ctx context.Context) {
	var workers sync.WaitGroup
	for range f.workers {
		workers.Go(func() { f.work(ctx) })
	}
	workers.Wait()
}

func (f *Feeder) work(ctx context.Context) {
	for {
		select {
		case document := <-f.queue:
			f.index(ctx, document)
		case <-ctx.Done():
			f.drain(ctx)
			return
		}
	}
}

// drain indexes what is queued at shutdown.
func (f *Feeder) drain(ctx context.Context) {
	for {
		select {
		case document := <-f.queue:
			f.index(ctx, document)
		default:
			return
		}
	}
}

// index submits one document under the submission timeout; the timeout
// outlives the cancellation of ctx so a shutdown still flushes the queue.
func (f *Feeder) index(ctx context.Context, document search.Document) {
	submitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), f.timeout)
	defer cancel()
	err := f.writer.Upsert(submitCtx, document)
	if err == nil {
		f.results.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", OutcomeIndexed)))
		return
	}
	f.results.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", OutcomeFailed)))
	f.logger.WarnContext(ctx, "search indexing failed; the message is delivered but not indexed", "error_class", search.Outcome(err))
}
