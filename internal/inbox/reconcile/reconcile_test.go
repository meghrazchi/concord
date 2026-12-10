package reconcile_test

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/mailstore"
	"github.com/meghrazchi/concord/internal/inbox/reconcile"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// fakeSync is an in-memory InboxSyncService. Lists are served two items a
// page so paging is exercised.
type fakeSync struct {
	mu        sync.Mutex
	domains   []*corev1.InboundDomain
	mailboxes map[string][]*corev1.Mailbox
	aliases   map[string][]*corev1.Alias
	routes    map[string]bool
	// appPasswords are the active app password hashes by domain and mailbox.
	appPasswords map[string]map[string][]*corev1.AppPasswordHash
	// shares are the grants of shared mailboxes by domain and mailbox.
	shares    map[string]map[string][]*corev1.MailboxShareGrant
	reports   []*corev1.ReportMailboxStatusRequest
	failOn    map[string]error
	inflight  atomic.Int32
	maxFlight atomic.Int32
	delay     time.Duration
	endless   bool
}

func newSync() *fakeSync {
	return &fakeSync{
		mailboxes: map[string][]*corev1.Mailbox{}, aliases: map[string][]*corev1.Alias{}, routes: map[string]bool{}, failOn: map[string]error{},
		appPasswords: map[string]map[string][]*corev1.AppPasswordHash{}, shares: map[string]map[string][]*corev1.MailboxShareGrant{},
	}
}

func page[T any](items []T, token string) ([]T, string) {
	start, _ := strconv.Atoi(token)
	end := min(start+2, len(items))
	next := ""
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	return items[start:end], next
}

func (f *fakeSync) fail(op, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failOn[op+":"+key]; err != nil {
		return err
	}
	return f.failOn[op]
}

func (f *fakeSync) ListInboundDomains(_ context.Context, request *connect.Request[corev1.ListInboundDomainsRequest]) (*connect.Response[corev1.ListInboundDomainsResponse], error) {
	if request.Msg.GetShard() != "default" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("shard"))
	}
	if err := f.fail("domains", ""); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.endless {
		return connect.NewResponse(&corev1.ListInboundDomainsResponse{Page: &corev1.PageResponse{NextPageToken: "0"}}), nil
	}
	items, next := page(f.domains, request.Msg.GetPage().GetPageToken())
	return connect.NewResponse(&corev1.ListInboundDomainsResponse{Domains: items, Page: &corev1.PageResponse{NextPageToken: next}}), nil
}

func (f *fakeSync) ListDomainMailboxes(_ context.Context, request *connect.Request[corev1.ListDomainMailboxesRequest]) (*connect.Response[corev1.ListDomainMailboxesResponse], error) {
	n := f.inflight.Add(1)
	defer f.inflight.Add(-1)
	for {
		m := f.maxFlight.Load()
		if n <= m || f.maxFlight.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(f.delay)
	if err := f.fail("mailboxes", request.Msg.GetDomainId()); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var all []*corev1.Mailbox
	for _, m := range f.mailboxes[request.Msg.GetDomainId()] {
		all = append(all, proto.CloneOf(m))
	}
	items, next := page(all, request.Msg.GetPage().GetPageToken())
	var hashes []*corev1.MailboxAppPasswordHashes
	for _, m := range items {
		if h := f.appPasswords[request.Msg.GetDomainId()][m.GetId()]; len(h) > 0 {
			hashes = append(hashes, &corev1.MailboxAppPasswordHashes{MailboxId: m.GetId(), Hashes: h})
		}
	}
	var grants []*corev1.MailboxShareGrants
	for _, m := range items {
		if g := f.shares[request.Msg.GetDomainId()][m.GetId()]; len(g) > 0 {
			grants = append(grants, &corev1.MailboxShareGrants{MailboxId: m.GetId(), Grants: g})
		}
	}
	return connect.NewResponse(&corev1.ListDomainMailboxesResponse{
		Mailboxes: items, Page: &corev1.PageResponse{NextPageToken: next}, AppPasswords: hashes, MailboxShares: grants,
	}), nil
}

func (f *fakeSync) ListDomainAliases(_ context.Context, r *connect.Request[corev1.ListDomainAliasesRequest]) (*connect.Response[corev1.ListDomainAliasesResponse], error) {
	if err := f.fail("aliases", r.Msg.GetDomainId()); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	items, next := page(f.aliases[r.Msg.GetDomainId()], r.Msg.GetPage().GetPageToken())
	return connect.NewResponse(&corev1.ListDomainAliasesResponse{
		Aliases: items, Page: &corev1.PageResponse{NextPageToken: next}, HasRoutes: f.routes[r.Msg.GetDomainId()],
	}), nil
}

func (f *fakeSync) ReportMailboxStatus(_ context.Context, r *connect.Request[corev1.ReportMailboxStatusRequest]) (*connect.Response[corev1.ReportMailboxStatusResponse], error) {
	if err := f.fail("report", r.Msg.GetMailboxId()); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reports = append(f.reports, r.Msg)
	for _, list := range f.mailboxes {
		for _, m := range list {
			if m.GetId() == r.Msg.GetMailboxId() && m.GetUpdateTime().AsTime().Equal(r.Msg.GetObservedUpdateTime().AsTime()) {
				m.Status, m.StatusReason = r.Msg.GetStatus(), r.Msg.GetStatusReason()
				return connect.NewResponse(&corev1.ReportMailboxStatusResponse{Applied: true}), nil
			}
		}
	}
	return connect.NewResponse(&corev1.ReportMailboxStatusResponse{}), nil
}

func (f *fakeSync) takeReports() []*corev1.ReportMailboxStatusRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.reports
	f.reports = nil
	return r
}

var baseTime = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func mbx(id, dom, addr string, active bool) *corev1.Mailbox {
	return &corev1.Mailbox{
		Id: id, DomainId: dom, Address: addr, QuotaBytes: 1 << 30, Active: active,
		Status: corev1.MailboxStatus_MAILBOX_STATUS_PROVISIONING, UpdateTime: timestamppb.New(baseTime),
	}
}

// world is two domains: a.test with two mailboxes (one inactive), an
// alias and routes; b.test with a catch-all and routes.
func world() *fakeSync {
	syncServer := newSync()
	syncServer.domains = []*corev1.InboundDomain{
		{OrgId: "org_1", DomainId: "dom_a", Name: "a.test"},
		{OrgId: "org_2", DomainId: "dom_b", Name: "B.test"},
		{OrgId: "org_2", DomainId: "dom_c", Name: "c.test"},
	}
	syncServer.mailboxes["dom_a"] = []*corev1.Mailbox{
		mbx("mbx_1", "dom_a", "ana@a.test", true),
		mbx("mbx_2", "dom_a", "old@a.test", false),
		mbx("mbx_3", "dom_a", "bo@a.test", true),
	}
	syncServer.aliases["dom_a"] = []*corev1.Alias{
		{Id: "als_1", DomainId: "dom_a", LocalPart: "sales", Address: "sales@a.test", Targets: []string{"Ana@a.test", "old@a.test", "x@elsewhere.test"}},
	}
	syncServer.routes["dom_a"] = true
	syncServer.aliases["dom_b"] = []*corev1.Alias{{Id: "als_2", DomainId: "dom_b", LocalPart: "*", Address: "*@b.test", Targets: []string{"ana@a.test"}}}
	syncServer.routes["dom_b"] = true
	return syncServer
}

type env struct {
	sync  *fakeSync
	store *mailstore.Memory
	clk   *clock.Manual
	r     *reconcile.Reconciler
	rd    *sdkmetric.ManualReader
}

func newEnv(t *testing.T, f *fakeSync, o reconcile.Options) *env {
	t.Helper()
	e := &env{sync: f, store: mailstore.NewMemory(), clk: clock.NewManual(baseTime), rd: sdkmetric.NewManualReader()}
	o.Sync, o.Store, o.Clock = f, e.store, e.clk
	o.Meter = sdkmetric.NewMeterProvider(sdkmetric.WithReader(e.rd)).Meter("t")
	r, err := reconcile.New(o)
	require.NoError(t, err)
	e.r = r
	return e
}

func (e *env) get(t *testing.T, kind mailstore.Kind, name string) mailstore.Principal {
	t.Helper()
	p, ok := e.store.Get(kind, name)
	require.True(t, ok, "%s %s missing", kind, name)
	return p
}

func TestCreatesDesiredState(t *testing.T) {
	t.Parallel()
	env := newEnv(t, world(), reconcile.Options{})
	require.NoError(t, env.r.Pass(t.Context()))

	env.get(t, mailstore.KindDomain, "a.test")
	assert.Equal(t, "dom_b", env.get(t, mailstore.KindDomain, "b.test").Ref)
	ana := env.get(t, mailstore.KindAccount, "ana@a.test")
	assert.Equal(t, []string{"ana@a.test"}, ana.Emails)
	assert.True(t, ana.Login)
	assert.Equal(t, int64(1<<30), ana.QuotaBytes)
	assert.Equal(t, "mbx_1", ana.Ref)
	old := env.get(t, mailstore.KindAccount, "old@a.test")
	assert.False(t, old.Login, "an inactive mailbox cannot log in")
	assert.Empty(t, old.Emails, "an inactive mailbox receives nothing")
	sales := env.get(t, mailstore.KindList, "concord-alias-als_1")
	assert.Equal(t, []string{"sales@a.test"}, sales.Emails)
	assert.Equal(t, []string{"ana@a.test"}, sales.Members, "only active managed accounts are members")
	assert.Equal(t, []string{"@a.test"}, env.get(t, mailstore.KindList, "concord-routes-a.test").Emails)
	assert.Equal(t, []string{"@b.test"}, env.get(t, mailstore.KindList, "concord-alias-als_2").Emails)
	_, ok := env.store.Get(mailstore.KindList, "concord-routes-b.test")
	assert.False(t, ok, "the catch-all already accepts route addresses")
	_, ok = env.store.Get(mailstore.KindList, "concord-routes-c.test")
	assert.False(t, ok)

	reports := env.sync.takeReports()
	require.Len(t, reports, 3)
	for _, r := range reports {
		assert.Equal(t, corev1.MailboxStatus_MAILBOX_STATUS_ACTIVE, r.GetStatus())
		assert.Equal(t, "org_1", r.GetOrgId())
		assert.True(t, r.GetObservedUpdateTime().AsTime().Equal(baseTime))
	}
	assert.Equal(t, baseTime, env.r.LastSuccess())

	calls := env.store.Calls()
	require.NoError(t, env.r.Pass(t.Context()))
	assert.Equal(t, calls, env.store.Calls(), "a converged pass changes nothing")
	assert.Empty(t, env.sync.takeReports(), "unchanged statuses are not reported again")
}

func TestUpdatesAndDeletes(t *testing.T) {
	t.Parallel()
	syncServer := world()
	env := newEnv(t, syncServer, reconcile.Options{})
	env.store.AddUnmanaged(mailstore.Principal{Kind: mailstore.KindAccount, Name: "postmaster", Emails: []string{"postmaster@a.test"}})
	require.NoError(t, env.r.Pass(t.Context()))
	env.sync.takeReports()

	syncServer.mu.Lock()
	syncServer.mailboxes["dom_a"][0].QuotaBytes = 5 << 30
	syncServer.mailboxes["dom_a"][0].Active = false
	syncServer.mailboxes["dom_a"][0].UpdateTime = timestamppb.New(baseTime.Add(time.Minute))
	syncServer.mailboxes["dom_a"][0].Status = corev1.MailboxStatus_MAILBOX_STATUS_PROVISIONING // the core does this on change
	syncServer.mailboxes["dom_a"] = syncServer.mailboxes["dom_a"][:1]
	syncServer.aliases["dom_a"] = nil
	syncServer.domains = syncServer.domains[:1]
	syncServer.mu.Unlock()

	require.NoError(t, env.r.Pass(t.Context()))
	ana := env.get(t, mailstore.KindAccount, "ana@a.test")
	assert.Equal(t, int64(5<<30), ana.QuotaBytes)
	assert.False(t, ana.Login)
	for _, gone := range []mailstore.Key{
		{Kind: mailstore.KindAccount, Name: "bo@a.test"},
		{Kind: mailstore.KindList, Name: "concord-alias-als_1"},
		{Kind: mailstore.KindDomain, Name: "b.test"},
		{Kind: mailstore.KindList, Name: "concord-alias-als_2"},
	} {
		_, ok := env.store.Get(gone.Kind, gone.Name)
		assert.False(t, ok, gone.Name)
	}
	_, ok := env.store.Unmanaged("postmaster")
	assert.True(t, ok, "unmanaged principals are never touched")
	reports := env.sync.takeReports()
	require.Len(t, reports, 1)
	assert.True(t, reports[0].GetObservedUpdateTime().AsTime().Equal(baseTime.Add(time.Minute)))
}

func TestFailedReadDeletesNothing(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"domains", "mailboxes:dom_b", "aliases:dom_c"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			f := world()
			e := newEnv(t, f, reconcile.Options{})
			require.NoError(t, e.r.Pass(t.Context()))
			calls := e.store.Calls()
			f.mu.Lock()
			f.failOn[op] = connect.NewError(connect.CodeUnavailable, errors.New("down"))
			f.mailboxes["dom_a"] = nil
			f.mu.Unlock()
			require.Error(t, e.r.Pass(t.Context()))
			assert.Equal(t, calls, e.store.Calls(), "nothing is listed or changed")
			e.get(t, mailstore.KindAccount, "ana@a.test")
		})
	}
	t.Run("store list", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, world(), reconcile.Options{})
		e.store.Fail = func(op, _ string) error {
			if op == "list" {
				return mailstore.ErrUnavailable
			}
			return nil
		}
		require.ErrorIs(t, e.r.Pass(t.Context()), mailstore.ErrUnavailable)
		assert.True(t, e.r.LastSuccess().IsZero())
	})
	t.Run("endless listing", func(t *testing.T) {
		t.Parallel()
		f := world()
		f.endless = true
		e := newEnv(t, f, reconcile.Options{})
		require.Error(t, e.r.Pass(t.Context()))
	})
}

func TestBackoffAndFailedStatus(t *testing.T) {
	t.Parallel()
	env := newEnv(t, world(), reconcile.Options{BackoffMin: time.Second, BackoffMax: 4 * time.Second, FailAfter: 3})
	var attempts atomic.Int32
	reject := atomic.Bool{}
	reject.Store(true)
	env.store.Fail = func(op, name string) error {
		if op == "create" && name == "bo@a.test" {
			attempts.Add(1)
			if reject.Load() {
				return mailstore.ErrRejected
			}
		}
		return nil
	}
	err := env.r.Pass(t.Context())
	require.Error(t, err)
	assert.Equal(t, baseTime, env.r.LastSuccess(), "an item failure does not hold the lag")
	env.sync.takeReports()

	require.Error(t, env.r.Pass(t.Context()))
	assert.Equal(t, int32(1), attempts.Load(), "backing off: not retried yet")

	env.clk.Advance(time.Second)
	require.Error(t, env.r.Pass(t.Context()))
	assert.Equal(t, int32(2), attempts.Load())
	assert.Empty(t, env.sync.takeReports(), "two failures are not reported")

	env.clk.Advance(time.Second)
	require.Error(t, env.r.Pass(t.Context()))
	assert.Equal(t, int32(2), attempts.Load(), "the delay doubled")
	env.clk.Advance(time.Second)
	require.Error(t, env.r.Pass(t.Context()))
	assert.Equal(t, int32(3), attempts.Load())
	reports := env.sync.takeReports()
	require.Len(t, reports, 1)
	assert.Equal(t, corev1.MailboxStatus_MAILBOX_STATUS_FAILED, reports[0].GetStatus())
	assert.Equal(t, "rejected", reports[0].GetStatusReason())
	assert.Equal(t, "mbx_3", reports[0].GetMailboxId())

	for range 3 {
		env.clk.Advance(time.Hour)
		_ = env.r.Pass(t.Context())
	}
	assert.Empty(t, env.sync.takeReports(), "FAILED with the same reason is not reported again")
	assert.Equal(t, int32(6), attempts.Load(), "the delay is capped")

	reject.Store(false)
	env.clk.Advance(time.Hour)
	require.NoError(t, env.r.Pass(t.Context()))
	reports = env.sync.takeReports()
	require.Len(t, reports, 1)
	assert.Equal(t, corev1.MailboxStatus_MAILBOX_STATUS_ACTIVE, reports[0].GetStatus())
}

func TestBoundedDeletes(t *testing.T) {
	t.Parallel()
	f := world()
	e := newEnv(t, f, reconcile.Options{MaxDeletes: 2})
	for i := range 5 {
		require.NoError(t, e.store.Create(t.Context(), mailstore.Principal{Kind: mailstore.KindDomain, Name: "stale" + strconv.Itoa(i) + ".test", Ref: "dom_x"}))
	}
	require.Error(t, e.r.Pass(t.Context()))
	all, err := e.store.List(t.Context())
	require.NoError(t, err)
	stale := 0
	for _, p := range all {
		if p.Ref == "dom_x" {
			stale++
		}
	}
	assert.Equal(t, 3, stale)
}

func TestBoundedConcurrency(t *testing.T) {
	t.Parallel()
	f := newSync()
	for i := range 12 {
		f.domains = append(f.domains, &corev1.InboundDomain{OrgId: "org", DomainId: "dom_" + strconv.Itoa(i), Name: "d" + strconv.Itoa(i) + ".test"})
	}
	f.delay = 5 * time.Millisecond
	e := newEnv(t, f, reconcile.Options{Concurrency: 3})
	require.NoError(t, e.r.Pass(t.Context()))
	assert.LessOrEqual(t, f.maxFlight.Load(), int32(3))
	assert.Greater(t, f.maxFlight.Load(), int32(1))
}

func TestReportFailureIsRetried(t *testing.T) {
	t.Parallel()
	f := world()
	f.failOn["report:mbx_1"] = connect.NewError(connect.CodeUnavailable, errors.New("down"))
	e := newEnv(t, f, reconcile.Options{})
	require.Error(t, e.r.Pass(t.Context()))
	assert.Len(t, e.sync.takeReports(), 2)
	f.mu.Lock()
	delete(f.failOn, "report:mbx_1")
	f.mu.Unlock()
	require.NoError(t, e.r.Pass(t.Context()))
	reports := e.sync.takeReports()
	require.Len(t, reports, 1)
	assert.Equal(t, "mbx_1", reports[0].GetMailboxId())
}

func TestRunStopsOnCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	var waits []time.Duration
	f := world()
	f.failOn["domains"] = connect.NewError(connect.CodePermissionDenied, errors.New("no"))
	e := newEnv(t, f, reconcile.Options{Interval: 10 * time.Second, Wait: func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		if len(waits) == 3 {
			cancel()
		}
		return ctx.Err()
	}})
	done := make(chan struct{})
	go func() { e.r.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
	require.Len(t, waits, 3)
	for _, d := range waits {
		assert.InDelta(t, 10*time.Second, d, float64(time.Second)+1)
	}
}

func TestRunDefaultWait(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	e := newEnv(t, world(), reconcile.Options{Interval: time.Millisecond})
	e.r.Run(ctx)
	assert.False(t, e.r.LastSuccess().IsZero())
}

func TestCanceledPass(t *testing.T) {
	t.Parallel()
	e := newEnv(t, world(), reconcile.Options{})
	ctx, cancel := context.WithCancel(t.Context())
	e.store.Fail = func(op, _ string) error {
		if op == "create" {
			cancel()
			return mailstore.ErrUnavailable
		}
		return nil
	}
	require.ErrorIs(t, e.r.Pass(ctx), context.Canceled)
	assert.True(t, e.r.LastSuccess().IsZero())
}

func TestNew(t *testing.T) {
	t.Parallel()
	_, err := reconcile.New(reconcile.Options{})
	require.Error(t, err)
	r, err := reconcile.New(reconcile.Options{Sync: newSync(), Store: mailstore.NewMemory(), Shard: "other"})
	require.NoError(t, err)
	err = r.Pass(t.Context())
	require.Error(t, err)
}

func TestMetrics(t *testing.T) {
	t.Parallel()
	f := world()
	f.failOn["aliases:dom_a"] = connect.NewError(connect.CodeUnauthenticated, errors.New("x"))
	e := newEnv(t, f, reconcile.Options{})
	require.Error(t, e.r.Pass(t.Context()))
	e.clk.Advance(90 * time.Second)
	var rm metricdata.ResourceMetrics
	require.NoError(t, e.rd.Collect(t.Context(), &rm))
	found := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			found[m.Name] = true
			switch d := m.Data.(type) {
			case metricdata.Gauge[float64]:
				assert.InDelta(t, 90, d.DataPoints[0].Value, 0.001)
			case metricdata.Sum[int64]:
				attrs := d.DataPoints[0].Attributes
				op, _ := attrs.Value("op")
				class, _ := attrs.Value("class")
				assert.Equal(t, "list_aliases", op.AsString())
				assert.Equal(t, "auth", class.AsString())
			}
		}
	}
	assert.True(t, found["concord_inbox_reconcile_lag_seconds"])
	assert.True(t, found["concord_inbox_reconcile_duration_seconds"])
	assert.True(t, found["concord_inbox_reconcile_errors_total"])
}
