// Package orgcleanup removes what concord-inbox and its stores keep about an
// organization the Mail Core has purged (docs/COMPLIANCE.md section 3,
// docs/OPERATIONS.md section 6).
//
// The core deletes every database row of an organization 30 days after its
// deletion was requested, so afterwards nothing in the core's state names it.
// The core therefore leaves one record per purged organization
// (InboxSyncService.ListPurgedOrganizations) until this worker reports the
// cleanup done (CompleteOrganizationCleanup). For each listed organization
// the worker erases its documents from the search index, deletes its inbound
// attachments and its mailbox exports from object storage, and only then
// reports. Every step is idempotent and a failure leaves the record pending,
// so a crashed or repeated pass finishes what is left (ADR-013: the core owns
// the state, this is an adapter that carries out what it lists).
//
// The mail server is not handled here: the reconciler deletes the accounts,
// lists and domains of an organization that left the core's state
// (internal/inbox/reconcile), erasing each mailbox from the index first.
//
// Nothing here logs or labels a metric with more than an organization ID
// (logs) or a step and an error class (metrics).
package orgcleanup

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
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// DefaultInterval is the time between passes.
const DefaultInterval = 10 * time.Minute

// Steps of a cleanup, as metric label values and error context: a closed set.
const (
	stepList        = "list"
	stepSearch      = "search"
	stepAttachments = "attachments"
	stepExports     = "exports"
	stepComplete    = "complete"
)

// Sync is the part of the InboxSyncService client the worker uses.
type Sync interface {
	ListPurgedOrganizations(context.Context, *connect.Request[corev1.ListPurgedOrganizationsRequest]) (*connect.Response[corev1.ListPurgedOrganizationsResponse], error)
	CompleteOrganizationCleanup(context.Context, *connect.Request[corev1.CompleteOrganizationCleanupRequest]) (*connect.Response[corev1.CompleteOrganizationCleanupResponse], error)
}

// SearchEraser removes every document of an organization from the search
// index (search.Eraser; the worker needs only the organization form). The
// erase is idempotent.
type SearchEraser interface {
	EraseOrg(ctx context.Context, orgID string) error
}

// ObjectEraser deletes every object one store holds for an organization
// (attach.S3, export.S3 and their doubles). It is idempotent.
type ObjectEraser interface {
	DeleteOrganization(ctx context.Context, orgID string) error
}

// Options configures a Worker.
type Options struct {
	// Sync lists the purged organizations and reports each cleanup
	// (required).
	Sync Sync
	// Search removes an organization's documents from the index. Nil (search
	// turned off) removes nothing.
	Search SearchEraser
	// Attachments deletes the organization's inbound attachments. Nil
	// (CONCORD_INBOX_ATTACHMENTS=none) deletes nothing.
	Attachments ObjectEraser
	// Exports deletes the organization's mailbox exports. Nil
	// (CONCORD_INBOX_EXPORTS=none) deletes nothing.
	Exports ObjectEraser
	// Interval is the time between passes (default 10 minutes), jittered by
	// 10%.
	Interval time.Duration
	// Clock is the time source (default the wall clock).
	Clock clock.Clock
	// Logger receives pass summaries and failures (organization IDs only).
	Logger *slog.Logger
	// Meter records the metrics (nil records nothing).
	Meter metric.Meter
	// Wait waits between passes (default a timer); tests replace it.
	Wait func(ctx context.Context, d time.Duration) error
}

// Worker runs the cleanup passes.
type Worker struct {
	sync     Sync
	steps    []step
	interval time.Duration
	clock    clock.Clock
	log      *slog.Logger
	wait     func(ctx context.Context, d time.Duration) error
	m        metrics

	mu          sync.Mutex
	lastSuccess time.Time
	started     time.Time
}

// step is one removal of a cleanup.
type step struct {
	name string
	run  func(ctx context.Context, orgID string) error
}

// New validates options and returns a Worker.
func New(options Options) (*Worker, error) {
	if options.Sync == nil {
		return nil, errors.New("orgcleanup: Sync is required")
	}
	worker := &Worker{
		sync: options.Sync, interval: options.Interval, clock: options.Clock, log: options.Logger, wait: options.Wait,
		steps: stepsOf(options),
	}
	if worker.interval <= 0 {
		worker.interval = DefaultInterval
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
		meter = noop.NewMeterProvider().Meter("orgcleanup")
	}
	var err error
	if worker.m, err = newMetrics(meter, worker.lag); err != nil {
		return nil, err
	}
	worker.started = worker.clock.Now()
	return worker, nil
}

// stepsOf lists the removals the options configure, in the order they run.
func stepsOf(options Options) []step {
	var steps []step
	if options.Search != nil {
		steps = append(steps, step{name: stepSearch, run: options.Search.EraseOrg})
	}
	if options.Attachments != nil {
		steps = append(steps, step{name: stepAttachments, run: options.Attachments.DeleteOrganization})
	}
	if options.Exports != nil {
		steps = append(steps, step{name: stepExports, run: options.Exports.DeleteOrganization})
	}
	return steps
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("orgcleanup wait: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

// Run runs passes until ctx is done. A failed pass is logged and counted;
// the next one starts after the interval.
func (w *Worker) Run(ctx context.Context) {
	for {
		if err := w.Pass(ctx); err != nil && ctx.Err() == nil {
			w.log.WarnContext(ctx, "inbox organization cleanup incomplete", "error_class", errorClass(err))
		}
		jitter := time.Duration((rand.Float64()*0.2 - 0.1) * float64(w.interval)) //nolint:gosec // jitter, not security
		if w.wait(ctx, w.interval+jitter) != nil {
			return
		}
	}
}

// LastSuccess is when the last pass completed without a failure (zero before
// the first).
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

// Pass cleans up the purged organizations the core lists, oldest first. A
// failure of one organization does not stop the others; the returned error
// says that something failed and is retried at the next pass. The core
// lists a bounded batch, oldest first; the rest comes on later passes.
func (w *Worker) Pass(ctx context.Context) error {
	response, err := w.sync.ListPurgedOrganizations(ctx, connect.NewRequest(&corev1.ListPurgedOrganizationsRequest{}))
	if err != nil {
		w.m.recordError(ctx, stepList, err)
		return fmt.Errorf("orgcleanup: list purged organizations: %w", err)
	}
	var errs []error
	for _, orgID := range response.Msg.GetOrgIds() {
		if ctx.Err() != nil {
			return fmt.Errorf("orgcleanup: %w", ctx.Err())
		}
		if err := w.cleanup(ctx, orgID); err != nil {
			w.m.cleanups.Add(ctx, 1, outcomeAttribute(outcomeFailed))
			w.log.WarnContext(ctx, "inbox organization cleanup failed", "org_id", orgID, "error_class", errorClass(err))
			errs = append(errs, err)
			continue
		}
		w.m.cleanups.Add(ctx, 1, outcomeAttribute(outcomeCompleted))
		w.log.InfoContext(ctx, "inbox organization cleanup done", "org_id", orgID)
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	w.mu.Lock()
	w.lastSuccess = w.clock.Now()
	w.mu.Unlock()
	return nil
}

// cleanup removes what the stores hold for one organization, then reports
// it. The report comes last, so a failure anywhere leaves the record
// pending.
func (w *Worker) cleanup(ctx context.Context, orgID string) error {
	for _, removal := range w.steps {
		if err := removal.run(ctx, orgID); err != nil {
			w.m.recordError(ctx, removal.name, err)
			return fmt.Errorf("orgcleanup: %s: %w", removal.name, err)
		}
	}
	if _, err := w.sync.CompleteOrganizationCleanup(ctx, connect.NewRequest(&corev1.CompleteOrganizationCleanupRequest{OrgId: orgID})); err != nil {
		w.m.recordError(ctx, stepComplete, err)
		return fmt.Errorf("orgcleanup: %s: %w", stepComplete, err)
	}
	return nil
}

// errorClass names why an error happened, for logs and metrics: never its
// text, which may name hosts or organizations.
func errorClass(err error) string {
	var connectErr *connect.Error
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &connectErr):
		return "core_" + connectErr.Code().String()
	default:
		return "error"
	}
}
