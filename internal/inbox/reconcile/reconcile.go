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
	"github.com/meghrazchi/concord/internal/search"
)

// SearchEraser removes a mailbox's documents from the search index
// (search.Eraser; the reconciler needs only the mailbox form). The erase is
// idempotent: erasing a mailbox with nothing indexed succeeds.
type SearchEraser interface {
	EraseMailbox(ctx context.Context, orgID, mailboxID string) error
}

// Outcomes of concord_inbox_search_erases_total: a closed set.
const (
	// EraseDone: the index no longer holds the mailbox's documents.
	EraseDone = "erased"
	// EraseFailed: the index could not apply the erase; the mailbox's account
	// stays on the server and the next pass (after the backoff) retries.
	EraseFailed = "failed"
	// EraseUnscoped: the account carries no organization (it was stored
	// before accounts recorded it) or no valid mailbox reference, so there
	// is no scope to erase by; the account is deleted without an erase.
	EraseUnscoped = "unscoped"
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
	// Sharer applies shared mailboxes to the mail server. Nil leaves them
	// out: the reconciler then ignores the core's grants.
	Sharer mailstore.Sharer
	// ShareRefresh is how often an account with shares has them applied
	// again although nothing changed (default 1h), so folders the user
	// created since are shared too.
	ShareRefresh time.Duration
	// Search erases a deleted mailbox's documents from the search index
	// before its account is deleted. Nil (search turned off) erases nothing.
	Search SearchEraser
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
	sharer                 mailstore.Sharer
	shareRefresh           time.Duration
	search                 SearchEraser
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

	// sharedAt is when shares were last applied to each account, in this
	// process.
	sharedMu sync.Mutex
	sharedAt map[string]time.Time

	mu          sync.Mutex
	lastSuccess time.Time
	started     time.Time
}

// New validates o and returns a Reconciler.
func New(options Options) (*Reconciler, error) {
	if options.Sync == nil || options.Store == nil {
		return nil, errors.New("reconcile: Sync and Store are required")
	}
	reconciler := &Reconciler{
		sync: options.Sync, store: options.Store, sharer: options.Sharer, shareRefresh: options.ShareRefresh,
		sharedAt: map[string]time.Time{}, search: options.Search, shard: options.Shard, interval: options.Interval, concurrency: options.Concurrency,
		maxDeletes: options.MaxDeletes, failAfter: options.FailAfter, backoffMin: options.BackoffMin, backoffMax: options.BackoffMax,
		clock: options.Clock, log: options.Logger, wait: options.Wait,
		back: backoffs{items: map[mailstore.Key]*itemState{}},
	}
	if reconciler.shard == "" {
		reconciler.shard = "default"
	}
	reconciler.interval = orDefault(reconciler.interval, 15*time.Second)
	reconciler.shareRefresh = orDefault(reconciler.shareRefresh, time.Hour)
	reconciler.backoffMin = orDefault(reconciler.backoffMin, 15*time.Second)
	reconciler.backoffMax = max(orDefault(reconciler.backoffMax, 15*time.Minute), reconciler.backoffMin)
	reconciler.concurrency = orDefault(reconciler.concurrency, 8)
	reconciler.maxDeletes = orDefault(reconciler.maxDeletes, 100)
	reconciler.failAfter = orDefault(reconciler.failAfter, 3)
	if reconciler.clock == nil {
		reconciler.clock = clock.Real{}
	}
	if reconciler.log == nil {
		reconciler.log = slog.New(slog.DiscardHandler)
	}
	if reconciler.wait == nil {
		reconciler.wait = sleep
	}
	meter := options.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("reconcile")
	}
	var err error
	if reconciler.m, err = newMetrics(meter, reconciler.lag); err != nil {
		return nil, err
	}
	reconciler.started = reconciler.clock.Now()
	return reconciler, nil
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
	if r.sharer == nil {
		want = want.withoutShares()
	}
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
	for i := range have {
		haveBy[have[i].Key()] = have[i]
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
		existing := sortedOf(haveBy, kind)
		for i := range existing {
			principal := &existing[i]
			if _, ok := want.principals[principal.Key()]; ok {
				continue
			}
			if n >= r.maxDeletes {
				r.m.errors.Add(ctx, 1, metric.WithAttributes(attribute.String("op", "delete"), attribute.String("class", "limited")))
				failed = true
				break
			}
			n++
			if !r.do(ctx, "delete", *principal, results, func() error { return r.removePrincipal(ctx, principal) }) {
				failed = true
			}
		}
	}
	return failed
}

// removePrincipal deletes a principal that is no longer wanted. A mailbox's
// account first becomes a tombstone (no login, secrets or addresses, so it
// can neither be logged into nor receive mail), then its documents are
// erased from the search index, and only then is it deleted. The tombstone
// is the durable record that an erase is owed: while an erase fails it stays,
// inert, and the next pass retries.
func (r *Reconciler) removePrincipal(ctx context.Context, principal *mailstore.Principal) error {
	if principal.Kind == mailstore.KindAccount && !principal.PendingErase {
		err := r.store.Update(ctx, tombstone(principal))
		if err != nil && !errors.Is(err, mailstore.ErrNotFound) {
			return fmt.Errorf("tombstone account: %w", err)
		}
	}
	if err := r.eraseSearch(ctx, principal); err != nil {
		return err
	}
	err := r.store.Delete(ctx, principal.Kind, principal.Name)
	if err == nil || errors.Is(err, mailstore.ErrNotFound) {
		return nil
	}
	return fmt.Errorf("delete principal: %w", err)
}

// tombstone is the inert form of a deleted mailbox's account: it keeps its
// reference and organization (which the erase needs) and nothing else.
func tombstone(account *mailstore.Principal) mailstore.Principal {
	return mailstore.Principal{
		Kind: mailstore.KindAccount, Name: account.Name, Ref: account.Ref, OrgID: account.OrgID,
		QuotaBytes: account.QuotaBytes, PendingErase: true,
	}
}

// eraseSearch erases the documents of a mailbox account that is being
// deleted. It returns an error only when the index failed to apply the
// erase; nothing about the mailbox is logged.
func (r *Reconciler) eraseSearch(ctx context.Context, principal *mailstore.Principal) error {
	if r.search == nil || principal.Kind != mailstore.KindAccount {
		return nil
	}
	err := r.search.EraseMailbox(ctx, principal.OrgID, principal.Ref)
	outcome := EraseDone
	switch {
	case err == nil:
	case errors.Is(err, search.ErrInvalidDocument):
		outcome, err = EraseUnscoped, nil
		r.log.WarnContext(ctx, "search erase skipped: the account has no organization or mailbox reference")
	default:
		outcome = EraseFailed
		err = fmt.Errorf("erase search documents: %w", err)
	}
	r.m.searchErases.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
	return err
}

// upserts creates and updates the wanted principals. It reports true when
// a change failed or was skipped.
func (r *Reconciler) upserts(ctx context.Context, want desired, haveBy map[mailstore.Key]mailstore.Principal, results map[mailstore.Key]result) bool {
	failed := false
	for _, kind := range mailstore.Kinds {
		wanted := sortedOf(want.principals, kind)
		for i := range wanted {
			principal := wanted[i]
			cur, exists := haveBy[principal.Key()]
			ok := true
			switch {
			case !exists:
				ok = r.do(ctx, "create", principal, results, func() error { return r.create(ctx, principal) })
			case !cur.Equal(&principal):
				ok = r.do(ctx, "update", principal, results, func() error { return r.update(ctx, principal, &cur) })
			case r.sharesDue(&principal):
				ok = r.do(ctx, "share_refresh", principal, results, func() error { return r.applyShares(ctx, &principal) })
			default:
				r.back.clear(principal.Key())
				results[principal.Key()] = resultOK
			}
			failed = failed || !ok
		}
	}
	return failed
}

// create creates principal. Shares are applied after the account exists, and their
// digest is recorded only once they are applied: the account is created
// without it, so a failed apply leaves a digest that differs from the wanted
// one and the next pass tries again.
func (r *Reconciler) create(ctx context.Context, principal mailstore.Principal) error {
	bare := principal
	bare.Shares, bare.SharesDigest = nil, ""
	if err := r.store.Create(ctx, bare); err != nil {
		return err //nolint:wrapcheck // the driver's classified error
	}
	if principal.SharesDigest == "" {
		return nil
	}
	if err := r.applyShares(ctx, &principal); err != nil {
		return err
	}
	return r.store.Update(ctx, principal) //nolint:wrapcheck // the driver's classified error
}

// update updates the server's principal cur to principal. When the shares changed,
// they are applied first and their digest recorded with the update, so a
// failed apply is retried.
func (r *Reconciler) update(ctx context.Context, principal mailstore.Principal, cur *mailstore.Principal) error {
	if principal.Kind == mailstore.KindAccount && principal.SharesDigest != cur.SharesDigest {
		if err := r.applyShares(ctx, &principal); err != nil {
			return err
		}
	}
	return r.store.Update(ctx, principal) //nolint:wrapcheck // the driver's classified error
}

// applyShares gives the server p's shares (none clears them) and notes when.
func (r *Reconciler) applyShares(ctx context.Context, principal *mailstore.Principal) error {
	if r.sharer == nil {
		return nil
	}
	if err := r.sharer.ApplyShares(ctx, principal.Name, principal.Shares); err != nil {
		return fmt.Errorf("apply shares: %w", err)
	}
	r.sharedMu.Lock()
	defer r.sharedMu.Unlock()
	if len(principal.Shares) == 0 {
		delete(r.sharedAt, principal.Name)
	} else {
		r.sharedAt[principal.Name] = r.clock.Now()
	}
	return nil
}

// sharesDue reports whether an account whose server state is current has its
// shares applied again: folders the owner created since the last apply have
// no access list. It is also true after a restart, once per account.
func (r *Reconciler) sharesDue(p *mailstore.Principal) bool {
	if r.sharer == nil || p.Kind != mailstore.KindAccount || len(p.Shares) == 0 {
		return false
	}
	r.sharedMu.Lock()
	defer r.sharedMu.Unlock()
	last, applied := r.sharedAt[p.Name]
	return !applied || r.clock.Now().Sub(last) >= r.shareRefresh
}

// sortedOf returns the principals of one kind in name order.
func sortedOf(m map[mailstore.Key]mailstore.Principal, kind mailstore.Kind) []mailstore.Principal {
	var out []mailstore.Principal
	for key := range m {
		if key.Kind == kind {
			out = append(out, m[key])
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
func (r *Reconciler) do(ctx context.Context, action string, principal mailstore.Principal, results map[mailstore.Key]result, f func() error) bool {
	now := r.clock.Now()
	if r.back.waiting(principal.Key(), now) {
		results[principal.Key()] = resultSkipped
		return false
	}
	if err := f(); err != nil {
		class := mailstore.Class(err)
		n := r.back.fail(principal.Key(), class, now, r.backoffMin, r.backoffMax)
		results[principal.Key()] = resultFailed
		r.m.errors.Add(ctx, 1, metric.WithAttributes(attribute.String("op", action), attribute.String("class", class)))
		r.log.WarnContext(ctx, "inbox principal change failed",
			"action", action, "kind", string(principal.Kind), "ref", principal.Ref, "error_class", class, "failures", n)
		return false
	}
	r.back.clear(principal.Key())
	results[principal.Key()] = resultOK
	r.m.changes.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", string(principal.Kind)), attribute.String("action", action)))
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

func (b *backoffs) fail(k mailstore.Key, class string, now time.Time, minDelay, maxDelay time.Duration) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	state := b.items[k]
	if state == nil {
		state = &itemState{}
		b.items[k] = state
	}
	state.failures++
	state.class = class
	d := minDelay
	for i := 1; i < state.failures && d < maxDelay; i++ {
		d *= 2
	}
	state.next = now.Add(min(d, maxDelay)).UnixNano()
	return state.failures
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
	// searchErases counts the search erases of deleted mailboxes by outcome.
	searchErases metric.Int64Counter
}

func newMetrics(meter metric.Meter, lag func() time.Duration) (metrics, error) {
	var instruments metrics
	var errs [5]error
	instruments.duration, errs[0] = meter.Float64Histogram("concord_inbox_reconcile_duration_seconds",
		metric.WithDescription("Time to run one inbox reconcile pass."), metric.WithUnit("s"))
	instruments.errors, errs[1] = meter.Int64Counter("concord_inbox_reconcile_errors_total",
		metric.WithDescription("Inbox reconcile failures, by operation and error class."))
	instruments.changes, errs[2] = meter.Int64Counter("concord_inbox_reconcile_changes_total",
		metric.WithDescription("Mail server principals changed by the inbox reconciler, by kind and action."))
	instruments.searchErases, errs[4] = meter.Int64Counter("concord_inbox_search_erases_total",
		metric.WithDescription("Search index erases of deleted mailboxes, by outcome (erased, failed, unscoped)."))
	_, errs[3] = meter.Float64ObservableGauge("concord_inbox_reconcile_lag_seconds",
		metric.WithDescription("Seconds since the last successful inbox reconcile pass."), metric.WithUnit("s"),
		metric.WithFloat64Callback(func(_ context.Context, o metric.Float64Observer) error {
			o.Observe(lag().Seconds())
			return nil
		}))
	return instruments, errors.Join(errs[:]...)
}
