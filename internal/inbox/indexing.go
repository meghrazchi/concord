package inbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/inbox/searchindex"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/backend"
	"github.com/meghrazchi/concord/internal/search/indexer"
)

// settingsRetryInterval is the wait between attempts to apply the index
// settings while the search backend is unreachable.
const settingsRetryInterval = 5 * time.Second

// Indexing is the search indexing pipeline of the hook role: the feeder the
// hook queues delivered messages into, and the micro-batching indexer that
// writes them to the search backend (docs/INBOX.md section 7).
type Indexing struct {
	// Feeder is what the hook queues delivered messages into.
	Feeder  *searchindex.Feeder
	index   search.MailIndex
	indexer *indexer.Indexer
	logger  *slog.Logger
}

// openSearchIndex opens the search backend of cfg, or returns nil when
// search is turned off (CONCORD_SEARCH_DRIVER=none). It opens no connection.
// The hook indexes into it and the reconciler erases from it, so one process
// running both roles shares one backend (it matters for the memory driver).
func openSearchIndex(cfg *Config, meters metric.MeterProvider) (search.MailIndex, error) {
	if !cfg.Search.Enabled() {
		return nil, nil //nolint:nilnil // search is off: nothing to index into or erase from
	}
	index, err := backend.Open(cfg.Search, backend.Options{Env: cfg.Env, MeterProvider: meters})
	if err != nil {
		return nil, fmt.Errorf("inbox: search: %w", err)
	}
	return index, nil
}

// newIndexing builds the pipeline over index, or returns nil when search is
// turned off (index is nil). It opens no connection.
func newIndexing(cfg *Config, index search.MailIndex, deps service.Deps) (*Indexing, error) {
	if index == nil {
		return nil, nil //nolint:nilnil // search is off: nothing to index into
	}
	meters := deps.Telemetry.MeterProvider()
	options := cfg.Search.IndexerOptions()
	options.MeterProvider, options.Logger = meters, deps.Logger
	batcher, err := indexer.New(index, options)
	if err != nil {
		return nil, fmt.Errorf("inbox: search indexer: %w", err)
	}
	feeder, err := searchindex.New(searchindex.Options{
		Writer: batcher, QueueSize: cfg.IndexQueueSize, Workers: cfg.IndexWorkers, Timeout: cfg.IndexTimeout,
		Meter: deps.Telemetry.Meter(instrumentation), Logger: deps.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("inbox: search feeder: %w", err)
	}
	return &Indexing{Feeder: feeder, index: index, indexer: batcher, logger: deps.Logger}, nil
}

// Run applies the index settings (retrying while the backend is down; the
// feeder queues meanwhile) and runs the indexer and the feeder until ctx is
// canceled. It then indexes what the feeder still holds and stops the
// indexer last, so nothing queued at shutdown is lost.
func (i *Indexing) Run(ctx context.Context) {
	if !i.ensureSettings(ctx) {
		return
	}
	indexerCtx, stopIndexer := context.WithCancel(context.WithoutCancel(ctx))
	indexerDone := make(chan struct{})
	go func() {
		defer close(indexerDone)
		if err := i.indexer.Run(indexerCtx); err != nil {
			i.logger.ErrorContext(ctx, "search indexer stopped", "error_class", search.Outcome(err))
		}
	}()
	i.Feeder.Run(ctx)
	stopIndexer()
	<-indexerDone
}

// ensureSettings applies the index settings, retrying until they are
// applied; it returns false when ctx ends first.
func (i *Indexing) ensureSettings(ctx context.Context) bool {
	for {
		err := i.index.EnsureSettings(ctx)
		if err == nil {
			return true
		}
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return false
		}
		i.logger.WarnContext(ctx, "search index settings not applied; retrying", "error_class", search.Outcome(err))
		select {
		case <-time.After(settingsRetryInterval):
		case <-ctx.Done():
			return false
		}
	}
}
