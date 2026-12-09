// Package reconcile keeps the mail server (Stalwart) in step with the
// desired inbox state the Mail Core holds. It is level-triggered and
// idempotent: every pass reads the whole desired state of the shard, diffs
// it against the principals Concord manages on the server and applies the
// difference. Principals Concord does not manage are never touched.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/mailstore"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// Options configures a Reconciler.
type Options struct {
	// Sync reads the desired state and takes status reports (required).
	Sync Sync
	// Store is the mail server (required).
	Store mailstore.Store
	// Shard is the shard reconciled ("default" when empty).
	Shard string
	// Interval is the time between passes (default 15s), jittered ±10%.
	Interval time.Duration
	// Concurrency bounds the domains read at once (default 8).
	Concurrency int
	// MaxDeletes bounds the deletions of one pass (default 100), so a
	// wrong desired state cannot empty the server in one pass.
	MaxDeletes int
	// FailAfter is the consecutive failures after which a mailbox is
	// reported FAILED (default 3).
	FailAfter int
	// BackoffMin and BackoffMax bound the doubling per-item retry delay
	// (defaults 15s and 15m).
	BackoffMin, BackoffMax time.Duration
	// Clock is the time source (default the wall clock).
	Clock clock.Clock
	// Logger receives pass summaries and failures (no addresses).
	Logger *slog.Logger
	// Meter records the metrics (nil records nothing).
	Meter metric.Meter
	// Wait waits between passes (default a timer); tests replace it.
	Wait func(ctx context.Context, d time.Duration) error
}

// Reconciler runs reconcile passes.
type Reconciler struct {
	sync                   Sync
	store                  mailstore.Store
	shard                  string
	interval               time.Duration
	concurrency            int
	maxDeletes, failAfter  int
	backoffMin, backoffMax time.Duration
	clock                  clock.Clock
	log                    *slog.Logger
	wait                   func(ctx context.Context, d time.Duration) error
	m                      metrics

	back backoffs

	mu          sync.Mutex
	lastSuccess time.Time
	started     time.Time
}

// New validates o and returns a Reconciler.
func New(o Options) (*Reconciler, error) {
	if o.Sync == nil || o.Store == nil {
		return nil, errors.New("reconcile: Sync and Store are required")
	}
	r := &Reconciler{
		sync: o.Sync, store: o.Store, shard: o.Shard, interval: o.Interval, concurrency: o.Concurrency,
		maxDeletes: o.MaxDeletes, failAfter: o.FailAfter, backoffMin: o.BackoffMin, backoffMax: o.BackoffMax,
		clock: o.Clock, log: o.Logger, wait: o.Wait,
		back: backoffs{items: map[mailstore.Key]*itemState{}},
	}
	if r.shard == "" {
		r.shard = "default"
	}
	r.interval = orDefault(r.interval, 15*time.Second)
	r.backoffMin = orDefault(r.backoffMin, 15*time.Second)
	r.backoffMax = max(orDefault(r.backoffMax, 15*time.Minute), r.backoffMin)
	r.concurrency = orDefault(r.concurrency, 8)
	r.maxDeletes = orDefault(r.maxDeletes, 100)
	r.failAfter = orDefault(r.failAfter, 3)
	if r.clock == nil {
		r.clock = clock.Real{}
	}
	if r.log == nil {
		r.log = slog.New(slog.DiscardHandler)
	}
	if r.wait == nil {
		r.wait = sleep
	}
	meter := o.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("reconcile")
	}
	var err error
	if r.m, err = newMetrics(meter, r.lag); err != nil {
		return nil, err
	}
	r.started = r.clock.Now()
	return r, nil
}

func orDefault[T int | time.Duration](v, d T) T {
	if v <= 0 {
		return d
	}
	return v
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("reconcile wait: %w", ctx.Err())
	case <-t.C:
		return nil
	}
}

// Run runs passes until ctx is done. A failed pass is logged and counted;
// the next one starts after the interval.
func (r *Reconciler) Run(ctx context.Context) {
	for {
		if err := r.Pass(ctx); err != nil && ctx.Err() == nil {
			r.log.WarnContext(ctx, "inbox reconcile pass failed", "error_class", errorClass(err))
		}
		jitter := time.Duration((rand.Float64()*0.2 - 0.1) * float64(r.interval)) //nolint:gosec // jitter, not security
		if r.wait(ctx, r.interval+jitter) != nil {
			return
		}
	}
}

// LastSuccess is when the last pass completed (read the whole state and
// tried every change) (zero before the first).
func (r *Reconciler) LastSuccess() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastSuccess
}

// lag is the time since the last successful pass (since start before the
// first).
func (r *Reconciler) lag() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	since := r.lastSuccess
	if since.IsZero() {
		since = r.started
	}
	return r.clock.Now().Sub(since)
}

// result is what happened to one principal in a pass.
type result int

const (
	resultOK result = iota
	resultFailed
	resultSkipped
)

// Pass runs one reconcile pass. It returns an error when the desired or
// observed state cannot be read (nothing is changed then) or when any
// change failed.
func (r *Reconciler) Pass(ctx context.Context) error {
	start := r.clock.Now()
	defer func() {
		r.m.duration.Record(ctx, r.clock.Now().Sub(start).Seconds())
	}()
	states, err := r.fetch(ctx)
	if err != nil {
		var fe *fetchError
		op := "fetch"
		if errors.As(err, &fe) {
			op = fe.op
		}
		r.m.errors.Add(ctx, 1, metric.WithAttributes(attribute.String("op", op), attribute.String("class", errorClass(err))))
		return err
	}
	want := build(states)
	have, err := r.store.List(ctx)
	if err != nil {
		r.m.errors.Add(ctx, 1, metric.WithAttributes(attribute.String("op", "store_list"), attribute.String("class", mailstore.Class(err))))
		return fmt.Errorf("list mail store: %w", err)
	}
	results, failed := r.apply(ctx, want, have)
	failed = r.report(ctx, want, results) || failed
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("reconcile pass: %w", err)
	}
	// The pass completed: the whole state was read and every change tried.
	// Items that failed back off and are counted, but do not hold the lag
	// (one rejected mailbox must not look like a stalled reconciler).
	r.mu.Lock()
	r.lastSuccess = r.clock.Now()
	r.mu.Unlock()
	if failed {
		return errPartial
	}
	return nil
}

// errPartial: some changes or reports failed; they are retried.
var errPartial = errors.New("reconcile: some changes failed")

// apply makes the store match want. Deletions go first, in reverse
// dependency order (lists, accounts, domains), so an address moving
// between principals is free before it is claimed; then creations and
// updates in dependency order.
func (r *Reconciler) apply(ctx context.Context, want desired, have []mailstore.Principal) (map[mailstore.Key]result, bool) {
	results := map[mailstore.Key]result{}
	haveBy := make(map[mailstore.Key]mailstore.Principal, len(have))
	for _, p := range have {
		haveBy[p.Key()] = p
	}
	failed := r.deletes(ctx, want, haveBy, results)
	failed = r.upserts(ctx, want, haveBy, results) || failed
	return results, failed
}

// deletes removes the principals that are no longer wanted, at most
// maxDeletes per pass. It reports true when a change failed or was held.
func (r *Reconciler) deletes(ctx context.Context, want desired, haveBy map[mailstore.Key]mailstore.Principal, results map[mailstore.Key]result) bool {
	failed := false
	n := 0
	for _, kind := range slices.Backward(mailstore.Kinds) {
		for _, p := range sortedOf(haveBy, kind) {
			if _, ok := want.principals[p.Key()]; ok {
				continue
			}
			if n >= r.maxDeletes {
				r.m.errors.Add(ctx, 1, metric.WithAttributes(attribute.String("op", "delete"), attribute.String("class", "limited")))
				failed = true
				break
			}
			n++
			if !r.do(ctx, "delete", p, results, func() error {
				err := r.store.Delete(ctx, p.Kind, p.Name)
				if err == nil || errors.Is(err, mailstore.ErrNotFound) {
					return nil
				}
				return fmt.Errorf("delete principal: %w", err)
			}) {
				failed = true
			}
		}
	}
	return failed
}

// upserts creates and updates the wanted principals. It reports true when
// a change failed or was skipped.
func (r *Reconciler) upserts(ctx context.Context, want desired, haveBy map[mailstore.Key]mailstore.Principal, results map[mailstore.Key]result) bool {
	failed := false
	for _, kind := range mailstore.Kinds {
		for _, p := range sortedOf(want.principals, kind) {
			cur, exists := haveBy[p.Key()]
			ok := true
			switch {
			case !exists:
				ok = r.do(ctx, "create", p, results, func() error { return r.store.Create(ctx, p) })
			case !cur.Equal(&p):
				ok = r.do(ctx, "update", p, results, func() error { return r.store.Update(ctx, p) })
			default:
				r.back.clear(p.Key())
				results[p.Key()] = resultOK
			}
			failed = failed || !ok
		}
	}
	return failed
}

// sortedOf returns the principals of one kind in name order.
func sortedOf(m map[mailstore.Key]mailstore.Principal, kind mailstore.Kind) []mailstore.Principal {
	var out []mailstore.Principal
	for k, p := range m {
		if k.Kind == kind {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b mailstore.Principal) int {
		switch {
		case a.Name < b.Name:
			return -1
		case a.Name > b.Name:
			return 1
		}
		return 0
	})
	return out
}

// do runs one change unless the item is backing off, and records the
// outcome. It reports false when the change failed or was skipped.
func (r *Reconciler) do(ctx context.Context, action string, p mailstore.Principal, results map[mailstore.Key]result, f func() error) bool {
	now := r.clock.Now()
	if r.back.waiting(p.Key(), now) {
		results[p.Key()] = resultSkipped
		return false
	}
	if err := f(); err != nil {
		class := mailstore.Class(err)
		n := r.back.fail(p.Key(), class, now, r.backoffMin, r.backoffMax)
		results[p.Key()] = resultFailed
		r.m.errors.Add(ctx, 1, metric.WithAttributes(attribute.String("op", action), attribute.String("class", class)))
		r.log.WarnContext(ctx, "inbox principal change failed",
			"action", action, "kind", string(p.Kind), "ref", p.Ref, "error_class", class, "failures", n)
		return false
	}
	r.back.clear(p.Key())
	results[p.Key()] = resultOK
	r.m.changes.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", string(p.Kind)), attribute.String("action", action)))
	return true
}

// report writes the mailbox statuses that changed: ACTIVE once the account
// is applied, FAILED after FailAfter consecutive failures. It reports true
// when a report failed.
func (r *Reconciler) report(ctx context.Context, want desired, results map[mailstore.Key]result) bool {
	failed := false
	keys := make([]mailstore.Key, 0, len(want.mailboxes))
	for k := range want.mailboxes {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b mailstore.Key) int {
		if a.Name < b.Name {
			return -1
		}
		return 1
	})
	for _, k := range keys {
		ref := want.mailboxes[k]
		status, reason := corev1.MailboxStatus_MAILBOX_STATUS_UNSPECIFIED, ""
		switch results[k] {
		case resultOK:
			status = corev1.MailboxStatus_MAILBOX_STATUS_ACTIVE
		case resultFailed, resultSkipped:
			if n, class := r.back.get(k); n >= r.failAfter {
				status, reason = corev1.MailboxStatus_MAILBOX_STATUS_FAILED, class
			}
		}
		if status == corev1.MailboxStatus_MAILBOX_STATUS_UNSPECIFIED ||
			(ref.mbx.GetStatus() == status && ref.mbx.GetStatusReason() == reason) {
			continue
		}
		_, err := r.sync.ReportMailboxStatus(ctx, connect.NewRequest(&corev1.ReportMailboxStatusRequest{
			OrgId: ref.orgID, MailboxId: ref.mbx.GetId(), Status: status, StatusReason: reason,
			ObservedUpdateTime: timestamppb.New(ref.mbx.GetUpdateTime().AsTime()),
		}))
		if err != nil {
			failed = true
			r.m.errors.Add(ctx, 1, metric.WithAttributes(attribute.String("op", "report_status"), attribute.String("class", errorClass(err))))
			if ctx.Err() != nil {
				return true
			}
		}
	}
	return failed
}

// errorClass is a closed set of labels for an error.
func errorClass(err error) string {
	var ce *connect.Error
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, errTooManyPages):
		return "too_many_pages"
	case errors.As(err, &ce):
		switch ce.Code() {
		case connect.CodeUnauthenticated, connect.CodePermissionDenied:
			return "auth"
		case connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeNotFound:
			return "invalid"
		default:
			return "unavailable"
		}
	case errors.Is(err, mailstore.ErrNotFound), errors.Is(err, mailstore.ErrConflict),
		errors.Is(err, mailstore.ErrRejected), errors.Is(err, mailstore.ErrUnavailable):
		return mailstore.Class(err)
	case errors.Is(err, errPartial):
		return "partial"
	default:
		return "unavailable"
	}
}

func (b *backoffs) waiting(k mailstore.Key, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.items[k]
	return s != nil && now.UnixNano() < s.next
}

func (b *backoffs) fail(k mailstore.Key, class string, now time.Time, lo, hi time.Duration) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.items[k]
	if s == nil {
		s = &itemState{}
		b.items[k] = s
	}
	s.failures++
	s.class = class
	d := lo
	for i := 1; i < s.failures && d < hi; i++ {
		d *= 2
	}
	s.next = now.Add(min(d, hi)).UnixNano()
	return s.failures
}

func (b *backoffs) clear(k mailstore.Key) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.items, k)
}

func (b *backoffs) get(k mailstore.Key) (int, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.items[k]; s != nil {
		return s.failures, s.class
	}
	return 0, ""
}

// metrics are the reconciler's instruments. Labels are closed sets.
type metrics struct {
	duration metric.Float64Histogram
	errors   metric.Int64Counter
	changes  metric.Int64Counter
}

func newMetrics(meter metric.Meter, lag func() time.Duration) (metrics, error) {
	var m metrics
	var errs [4]error
	m.duration, errs[0] = meter.Float64Histogram("concord_inbox_reconcile_duration_seconds",
		metric.WithDescription("Time to run one inbox reconcile pass."), metric.WithUnit("s"))
	m.errors, errs[1] = meter.Int64Counter("concord_inbox_reconcile_errors_total",
		metric.WithDescription("Inbox reconcile failures, by operation and error class."))
	m.changes, errs[2] = meter.Int64Counter("concord_inbox_reconcile_changes_total",
		metric.WithDescription("Mail server principals changed by the inbox reconciler, by kind and action."))
	_, errs[3] = meter.Float64ObservableGauge("concord_inbox_reconcile_lag_seconds",
		metric.WithDescription("Seconds since the last successful inbox reconcile pass."), metric.WithUnit("s"),
		metric.WithFloat64Callback(func(_ context.Context, o metric.Float64Observer) error {
			o.Observe(lag().Seconds())
			return nil
		}))
	return m, errors.Join(errs[:]...)
}
