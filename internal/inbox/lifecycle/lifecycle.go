// Package lifecycle carries out what the Mail Core decides about the life of
// the mail stored in Stalwart (docs/COMPLIANCE.md, docs/INBOX.md section 9):
//
//   - retention purge: mail older than a mailbox's retention days is
//     destroyed on the mail server and removed from the search index;
//   - GDPR erasure on request: every message of a mailbox is destroyed and
//     its documents removed from the index;
//   - GDPR export on request: every message of a mailbox is written into an
//     mbox file, stored with a time-limited download link, and the file is
//     deleted when the link has expired.
//
// The core owns the state and the authorization (ADR-013): this package only
// reads the work through InboxSyncService and reports each outcome. It is
// level-triggered and idempotent, so a crashed or repeated pass finishes
// what is left: a request stays pending until its outcome is reported, a
// purge of mail already gone destroys nothing, and an erase from the index
// can be repeated. It runs as exactly one instance next to the reconciler.
//
// Nothing here logs or labels a metric with an address, a message or a
// download link.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/export"
	"github.com/meghrazchi/concord/internal/inbox/mailread"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// Defaults of Options.
const (
	DefaultInterval             = 10 * time.Minute
	DefaultBatchSize            = 200
	DefaultMaxBatchesPerMailbox = 50
	DefaultExportBatchSize      = 50
	DefaultMaxExportBytes       = 2 << 30
)

// pageSize is the page size asked of the core when listing.
const pageSize = 100

// maxPages bounds one listing, so a core that never ends a listing cannot
// hold a pass forever.
const maxPages = 10000

// Sync is the part of the InboxSyncService client the worker uses.
type Sync interface {
	ListInboundDomains(context.Context, *connect.Request[corev1.ListInboundDomainsRequest]) (*connect.Response[corev1.ListInboundDomainsResponse], error)
	ListDomainMailboxes(context.Context, *connect.Request[corev1.ListDomainMailboxesRequest]) (*connect.Response[corev1.ListDomainMailboxesResponse], error)
	ListDomainMailboxDataWork(context.Context, *connect.Request[corev1.ListDomainMailboxDataWorkRequest]) (*connect.Response[corev1.ListDomainMailboxDataWorkResponse], error)
	CompleteMailboxDataRequest(context.Context, *connect.Request[corev1.CompleteMailboxDataRequestRequest]) (*connect.Response[corev1.CompleteMailboxDataRequestResponse], error)
}

// SearchEraser removes documents from the search index (search.Eraser; the
// worker needs only the mailbox forms). Erases are idempotent.
type SearchEraser interface {
	EraseMailbox(ctx context.Context, orgID, mailboxID string) error
	EraseMailboxBefore(ctx context.Context, orgID, mailboxID string, before time.Time) error
}

// Options configures a Worker.
type Options struct {
	// Sync reads the work and reports outcomes (required).
	Sync Sync
	// Reader and Destroyer read and delete the stored mail (required).
	Reader    mailread.Reader
	Destroyer mailread.Destroyer
	// Search removes documents from the index. Nil (search turned off)
	// removes nothing from it.
	Search SearchEraser
	// Exports stores export files (default export.None: a request for an
	// export then fails with export_failed).
	Exports export.Store
	// Shard is the shard served ("default" when empty).
	Shard string
	// Interval is the time between passes (default 10 minutes), jittered
	// by 10%.
	Interval time.Duration
	// BatchSize is the messages destroyed per call (default 200).
	BatchSize int
	// MaxBatchesPerMailbox bounds the destroy calls for one mailbox in one
	// pass of the retention purge (default 50), so one mailbox with years of
	// mail cannot hold the others up; the next pass continues.
	MaxBatchesPerMailbox int
	// ExportBatchSize is the messages read per call of an export (default
	// 50): a batch is held in memory.
	ExportBatchSize int
	// MaxExportBytes bounds an export file (default 2 GiB); a larger
	// mailbox fails with export_failed.
	MaxExportBytes int64
	// TempDir holds the export file while it is written (default the
	// system's temporary directory).
	TempDir string
	// Clock is the time source (default the wall clock).
	Clock clock.Clock
	// Logger receives pass summaries and failures (no addresses, messages
	// or links).
	Logger *slog.Logger
	// Meter records the metrics (nil records nothing).
	Meter metric.Meter
	// Wait waits between passes (default a timer); tests replace it.
	Wait func(ctx context.Context, d time.Duration) error
}

// Worker runs the lifecycle passes.
type Worker struct {
	sync      Sync
	reader    mailread.Reader
	destroyer mailread.Destroyer
	search    SearchEraser
	exports   export.Store
	options   Options
	clock     clock.Clock
	log       *slog.Logger
	wait      func(ctx context.Context, d time.Duration) error
	m         metrics

	mu          sync.Mutex
	lastSuccess time.Time
	started     time.Time
	// indexClean are the mailboxes whose index is known to hold no document
	// older than their retention: a mailbox not in it gets one erase from
	// the index, which also covers a crash between destroying mail and
	// erasing its documents.
	indexClean map[string]struct{}
}

// New validates options and returns a Worker.
func New(options Options) (*Worker, error) {
	if options.Sync == nil || options.Reader == nil || options.Destroyer == nil {
		return nil, errors.New("lifecycle: Sync, Reader and Destroyer are required")
	}
	worker := &Worker{
		sync: options.Sync, reader: options.Reader, destroyer: options.Destroyer, search: options.Search, exports: options.Exports,
		options: options, clock: options.Clock, log: options.Logger, wait: options.Wait, indexClean: map[string]struct{}{},
	}
	if worker.options.Shard == "" {
		worker.options.Shard = "default"
	}
	worker.options.Interval = orDefault(worker.options.Interval, DefaultInterval)
	worker.options.BatchSize = orDefault(worker.options.BatchSize, DefaultBatchSize)
	worker.options.MaxBatchesPerMailbox = orDefault(worker.options.MaxBatchesPerMailbox, DefaultMaxBatchesPerMailbox)
	worker.options.ExportBatchSize = orDefault(worker.options.ExportBatchSize, DefaultExportBatchSize)
	worker.options.MaxExportBytes = orDefault(worker.options.MaxExportBytes, DefaultMaxExportBytes)
	if worker.exports == nil {
		worker.exports = export.None{}
	}
	if worker.clock == nil {
		worker.clock = clock.Real{}
	}
	if worker.log == nil {
		worker.log = slog.New(slog.DiscardHandler)
	}
	if worker.wait == nil {
		worker.wait = sleep
	}
	meter := options.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("lifecycle")
	}
	var err error
	if worker.m, err = newMetrics(meter, worker.lag); err != nil {
		return nil, err
	}
	worker.started = worker.clock.Now()
	return worker, nil
}

func orDefault[T int | int64 | time.Duration](value, fallback T) T {
	if value <= 0 {
		return fallback
	}
	return value
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("lifecycle wait: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

// Run runs passes until ctx is done. A failed pass is logged and counted;
// the next one starts after the interval.
func (w *Worker) Run(ctx context.Context) {
	for {
		if err := w.Pass(ctx); err != nil && ctx.Err() == nil {
			w.log.WarnContext(ctx, "inbox lifecycle pass incomplete", "error_class", errorClass(err))
		}
		jitter := time.Duration((rand.Float64()*0.2 - 0.1) * float64(w.options.Interval)) //nolint:gosec // jitter, not security
		if w.wait(ctx, w.options.Interval+jitter) != nil {
			return
		}
	}
}

// LastSuccess is when the last pass completed without a failure (zero
// before the first).
func (w *Worker) LastSuccess() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastSuccess
}

// lag is the time since the last pass without a failure (since start before
// the first).
func (w *Worker) lag() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	since := w.lastSuccess
	if since.IsZero() {
		since = w.started
	}
	return w.clock.Now().Sub(since)
}

// Pass runs one pass over every inbound domain of the shard: first the
// pending requests, then the retention purge. A failure of one mailbox or
// request does not stop the others; the returned error says that something
// failed and is retried at the next pass.
func (w *Worker) Pass(ctx context.Context) error {
	start := w.clock.Now()
	domains, err := w.listDomains(ctx)
	if err != nil {
		return err
	}
	var errs []error
	seen := map[string]struct{}{}
	for _, domain := range domains {
		if ctx.Err() != nil {
			return fmt.Errorf("lifecycle: %w", ctx.Err())
		}
		errs = append(errs, w.handleRequests(ctx, domain), w.purgeDomain(ctx, domain, start, seen))
	}
	w.forgetMailboxesNotIn(seen)
	if err := errors.Join(errs...); err != nil {
		return err
	}
	w.mu.Lock()
	w.lastSuccess = w.clock.Now()
	w.mu.Unlock()
	return nil
}

func (w *Worker) listDomains(ctx context.Context) ([]*corev1.InboundDomain, error) {
	var domains []*corev1.InboundDomain
	token := ""
	for range maxPages {
		response, err := w.sync.ListInboundDomains(ctx, connect.NewRequest(&corev1.ListInboundDomainsRequest{
			Shard: w.options.Shard, Page: &corev1.PageRequest{PageSize: 1000, PageToken: token},
		}))
		if err != nil {
			return nil, fmt.Errorf("lifecycle: list domains: %w", err)
		}
		domains = append(domains, response.Msg.GetDomains()...)
		if token = response.Msg.GetPage().GetNextPageToken(); token == "" {
			return domains, nil
		}
	}
	return nil, fmt.Errorf("lifecycle: list domains: %w", errTooManyPages)
}

var errTooManyPages = errors.New("the listing does not end")

// errorClass names why an error happened, for logs and metrics: never its
// text, which may name hosts or addresses.
func errorClass(err error) string {
	var connectErr *connect.Error
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, errTooManyPages):
		return "too_many_pages"
	case errors.As(err, &connectErr):
		switch connectErr.Code() {
		case connect.CodeUnauthenticated, connect.CodePermissionDenied:
			return "auth"
		case connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeNotFound:
			return "invalid"
		default:
			return "unavailable"
		}
	case errors.Is(err, mailread.ErrNotFound):
		return "not_found"
	default:
		return "unavailable"
	}
}
