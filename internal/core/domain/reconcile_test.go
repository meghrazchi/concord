package domain

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// recordingEvents is a ports.DomainEvents that records transitions and can
// fail.
type recordingEvents struct {
	mu      sync.Mutex
	changes []model.DomainStatusChange
	ends    []model.DomainEnd
	err     error
}

func (e *recordingEvents) DomainEnded(_ context.Context, tx ports.Stores, end model.DomainEnd) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if tx.Domains == nil {
		return errors.New("no transaction stores")
	}
	if e.err != nil {
		return e.err
	}
	e.ends = append(e.ends, end)
	return nil
}

func (e *recordingEvents) DomainStatusChanged(_ context.Context, tx ports.Stores, c model.DomainStatusChange) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if tx.Domains == nil {
		return errors.New("no transaction stores")
	}
	if e.err != nil {
		return e.err
	}
	e.changes = append(e.changes, c)
	return nil
}

func (e *recordingEvents) transitions() [][2]model.DomainStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([][2]model.DomainStatus, len(e.changes))
	for i := range e.changes {
		out[i] = [2]model.DomainStatus{e.changes[i].From, e.changes[i].Domain.Status}
	}
	return out
}

func withEvents(e ports.DomainEvents) opt { return func(d *Deps) { d.Events = e } }

func newReconciler(t *testing.T, f *fixture) *Reconciler {
	t.Helper()
	r, err := f.svc.NewReconciler(ReconcileConfig{})
	require.NoError(t, err)
	return r
}

func (f *fixture) domain(id model.DomainID) model.Domain {
	f.t.Helper()
	d, err := f.stores.Domains.GetDomain(f.t.Context(), f.orgA, id)
	require.NoError(f.t, err)
	return d
}

func (f *fixture) systemAudits(org model.OrgID) []string {
	f.t.Helper()
	page, err := f.stores.Audit.ListAudit(f.t.Context(), org, model.AuditFilter{}, model.PageRequest{})
	require.NoError(f.t, err)
	var out []string
	for i := range page.Items {
		if page.Items[i].ActorType == model.ActorSystem {
			out = append(out, page.Items[i].Action)
		}
	}
	return out
}

func runOnce(t *testing.T, r *Reconciler, want int) {
	t.Helper()
	n, err := r.RunOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, want, n, "domains claimed")
}

func TestReconcilerActivatesPendingDomainWithBackoff(t *testing.T) {
	t.Parallel()
	events := &recordingEvents{}
	fixture := newFixture(t, withEvents(events))
	reconciler := newReconciler(t, fixture)
	domain, plan := fixture.create(fixture.adminA, "acme.test")

	runOnce(t, reconciler, 1)
	got := fixture.domain(domain.ID)
	assert.Equal(t, model.DomainPending, got.Status)
	assert.Equal(t, 1, got.CheckFailures)
	assert.Equal(t, epoch, got.LastCheckedAt)
	assert.Equal(t, epoch.Add(time.Minute), got.NextCheckAt, "first retry after RetryMin")
	checks, err := fixture.stores.Domains.ListDNSChecks(t.Context(), fixture.orgA, domain.ID)
	require.NoError(t, err)
	assert.Len(t, checks, len(plan), "the scheduled check stores its results")
	runOnce(t, reconciler, 0)

	fixture.clock.Advance(time.Minute)
	runOnce(t, reconciler, 1)
	got = fixture.domain(domain.ID)
	assert.Equal(t, 2, got.CheckFailures)
	assert.Equal(t, fixture.clock.Now().Add(2*time.Minute), got.NextCheckAt, "the wait doubles")

	fixture.publish(plan)
	fixture.clock.Advance(2 * time.Minute)
	runOnce(t, reconciler, 1)
	got = fixture.domain(domain.ID)
	assert.Equal(t, model.DomainActive, got.Status)
	assert.Equal(t, fixture.clock.Now(), got.VerifiedAt)
	assert.Zero(t, got.CheckFailures)
	assert.Equal(t, fixture.clock.Now().Add(DefaultReconcileActiveInterval), got.NextCheckAt, "healthy domains are re-checked every 6 h")
	assert.Equal(t, [][2]model.DomainStatus{{model.DomainPending, model.DomainActive}}, events.transitions())
	assert.Equal(t, []string{ActionStatusPrefix + "active"}, fixture.systemAudits(fixture.orgA), "the transition is audited with the platform as actor")

	fixture.clock.Advance(DefaultReconcileActiveInterval - time.Second)
	runOnce(t, reconciler, 0)
}

func TestReconcilerDetectsDriftAndRecovery(t *testing.T) {
	t.Parallel()
	events := &recordingEvents{}
	fixture := newFixture(t, withEvents(events))
	reconciler := newReconciler(t, fixture)
	domain, plan := fixture.create(fixture.adminA, "acme.test")
	fixture.publish(plan)
	runOnce(t, reconciler, 1)
	require.Equal(t, model.DomainActive, fixture.domain(domain.ID).Status)

	// A temporary lookup failure keeps the domain active but retries soon.
	fixture.resolver.SetError("_dmarc.acme.test", model.ErrUnavailable)
	fixture.clock.Advance(DefaultReconcileActiveInterval)
	runOnce(t, reconciler, 1)
	got := fixture.domain(domain.ID)
	assert.Equal(t, model.DomainActive, got.Status)
	assert.Equal(t, 1, got.CheckFailures)
	assert.Equal(t, fixture.clock.Now().Add(time.Minute), got.NextCheckAt)
	fixture.resolver.SetError("_dmarc.acme.test", nil)

	// The return-path CNAME is removed.
	returnPath := find(t, plan, model.DNSReturnPath, model.DNSTypeCNAME)
	fixture.resolver.SetCNAME(returnPath.Name, "elsewhere.example")
	fixture.clock.Advance(time.Minute)
	runOnce(t, reconciler, 1)
	got = fixture.domain(domain.ID)
	assert.Equal(t, model.DomainDegradedDNS, got.Status)
	assert.Equal(t, 2, got.CheckFailures)
	checks, err := fixture.stores.Domains.ListDNSChecks(t.Context(), fixture.orgA, domain.ID)
	require.NoError(t, err)
	assert.Equal(t, model.DNSCheckMismatch, checkOf(t, checks, model.DNSReturnPath, model.DNSTypeCNAME).Status)

	// Still broken: the domain keeps its status and backs off.
	fixture.clock.Advance(2 * time.Minute)
	runOnce(t, reconciler, 1)
	assert.Equal(t, model.DomainDegradedDNS, fixture.domain(domain.ID).Status)

	// Fixed.
	fixture.resolver.SetCNAME(returnPath.Name, returnPath.Value)
	fixture.clock.Advance(time.Hour)
	runOnce(t, reconciler, 1)
	got = fixture.domain(domain.ID)
	assert.Equal(t, model.DomainActive, got.Status)
	assert.Zero(t, got.CheckFailures)
	assert.Equal(t, [][2]model.DomainStatus{
		{model.DomainPending, model.DomainActive},
		{model.DomainActive, model.DomainDegradedDNS},
		{model.DomainDegradedDNS, model.DomainActive},
	}, events.transitions())
	assert.ElementsMatch(t, []string{
		ActionStatusPrefix + "active", ActionStatusPrefix + "degraded_dns", ActionStatusPrefix + "active",
	}, fixture.systemAudits(fixture.orgA))
}

func TestReconcilerSkipsExpiredPausedAndForeignDomains(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := newReconciler(t, f)
	f.create(f.adminA, "acme.test")
	other, _ := f.create(f.adminB, "globex.test")
	_, err := f.stores.Domains.UpdateDomainStatus(t.Context(), f.orgB, other.ID, model.DomainPaused, epoch)
	require.NoError(t, err)

	f.clock.Advance(DefaultReconcilePendingExpiry + time.Second)
	runOnce(t, r, 0)
}

func TestReconcilerEventFailureRollsBack(t *testing.T) {
	t.Parallel()
	events := &recordingEvents{err: errors.New("webhook store down")}
	fixture := newFixture(t, withEvents(events))
	reconciler := newReconciler(t, fixture)
	domain, plan := fixture.create(fixture.adminA, "acme.test")
	fixture.publish(plan)

	runOnce(t, reconciler, 1)
	got := fixture.domain(domain.ID)
	assert.Equal(t, model.DomainPending, got.Status, "the transition is rolled back")
	assert.True(t, got.LastCheckedAt.IsZero(), "and so is the schedule")
	assert.Empty(t, fixture.systemAudits(fixture.orgA))

	events.err = nil
	fixture.clock.Advance(DefaultReconcileLease)
	runOnce(t, reconciler, 1)
	assert.Equal(t, model.DomainActive, fixture.domain(domain.ID).Status, "retried when the lease ends")
}

func TestReconcilerDiscardsWorkOfALostClaim(t *testing.T) {
	t.Parallel()
	events := &recordingEvents{}
	fixture := newFixture(t, withEvents(events))
	reconciler := newReconciler(t, fixture)
	domain, plan := fixture.create(fixture.adminA, "acme.test")
	fixture.publish(plan)

	claimed, err := fixture.stores.Domains.ClaimDomainChecks(t.Context(), fixture.clock.Now(), reconciler.cfg.Lease, epoch, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	// Another replica claims the domain after this lease would have ended.
	_, err = fixture.stores.Domains.ClaimDomainChecks(t.Context(), claimed[0].NextCheckAt, reconciler.cfg.Lease, epoch, 1)
	require.NoError(t, err)

	reconciler.reconcile(t.Context(), claimed[0])
	assert.Equal(t, model.DomainPending, fixture.domain(domain.ID).Status, "nothing is committed")
	assert.Empty(t, events.transitions())

	// A domain deleted between claim and check is skipped quietly.
	gone := claimed[0]
	gone.ID = model.NewDomainID(model.UUID{1})
	reconciler.reconcile(t.Context(), gone)
}

func TestReconcilerStopsAtTheLeaseEnd(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := newReconciler(t, f)
	d, plan := f.create(f.adminA, "acme.test")
	f.publish(plan)
	stale := f.domain(d.ID)
	stale.NextCheckAt = f.clock.Now() // the lease has already ended
	r.reconcile(t.Context(), stale)
	assert.True(t, f.domain(d.ID).LastCheckedAt.IsZero())
}

type failingClaims struct {
	ports.DomainStore
}

func (failingClaims) ClaimDomainChecks(context.Context, time.Time, time.Duration, time.Time, int) ([]model.Domain, error) {
	return nil, model.ErrUnavailable
}

type failingLoads struct {
	ports.DomainStore
}

func (failingLoads) GetDomain(context.Context, model.OrgID, model.DomainID) (model.Domain, error) {
	return model.Domain{}, model.ErrUnavailable
}

func TestReconcilerStoreFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t, func(d *Deps) { d.Domains = failingClaims{d.Domains} })
	r := newReconciler(t, f)
	_, err := r.RunOnce(t.Context())
	require.ErrorIs(t, err, model.ErrUnavailable)

	g := newFixture(t, func(d *Deps) { d.Domains = failingLoads{d.Domains} })
	r = newReconciler(t, g)
	runOnce(t, r, 0)
	d := model.Domain{ID: model.NewDomainID(model.UUID{1}), OrgID: g.orgA, NextCheckAt: g.clock.Now().Add(time.Minute)}
	r.reconcile(t.Context(), d) // logged, not panicking
}

type failingSchedules struct {
	ports.DomainStore
}

func (failingSchedules) ScheduleDomainCheck(context.Context, model.OrgID, model.DomainID, model.DomainCheckSchedule) error {
	return model.ErrUnavailable
}

// scheduleFailingTx wraps the transactor so the stores inside a transaction
// fail to write the schedule.
type scheduleFailingTx struct{ ports.Transactor }

func (t scheduleFailingTx) InTenantTx(ctx context.Context, org model.OrgID, fn func(context.Context, ports.Stores) error) error {
	return t.Transactor.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		tx.Domains = failingSchedules{tx.Domains}
		return fn(ctx, tx)
	})
}

func TestReconcilerCommitFailure(t *testing.T) {
	t.Parallel()
	f := newFixture(t, func(d *Deps) { d.Tx = scheduleFailingTx{d.Tx} })
	r := newReconciler(t, f)
	d, _ := f.create(f.adminA, "acme.test")
	runOnce(t, r, 1)
	assert.True(t, f.domain(d.ID).LastCheckedAt.IsZero())
}

func TestReconcilerMetrics(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	f := newFixture(t, func(d *Deps) { d.Meter = meter })
	r := newReconciler(t, f)
	_, plan := f.create(f.adminA, "acme.test")
	runOnce(t, r, 1)
	f.publish(plan)
	f.clock.Advance(time.Minute)
	runOnce(t, r, 1)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	sums := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if s, ok := m.Data.(metricdata.Sum[int64]); ok {
				for _, dp := range s.DataPoints {
					sums[m.Name] += dp.Value
					for _, kv := range dp.Attributes.ToSlice() {
						assert.NotContains(t, kv.Value.String(), "acme", "%s: no domain names in attributes", m.Name)
					}
				}
			}
		}
	}
	assert.Equal(t, int64(2), sums["concord_domain_dns_checks_total"])
	assert.Equal(t, int64(1), sums["concord_domain_status_transitions_total"])
	assert.Positive(t, sums["concord_domain_dns_record_failures_total"])
}

func TestReconcilerRunStopsWithContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		r, err := f.svc.NewReconciler(ReconcileConfig{PollInterval: time.Minute, Concurrency: 1})
		require.NoError(t, err)
		f.create(f.adminA, "acme.test")
		f.create(f.adminA, "globex.test")
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		synctest.Wait()
		// A full batch makes Run claim again at once: both domains are checked.
		page, err := f.stores.Domains.ListDomains(t.Context(), f.orgA, model.PageRequest{})
		require.NoError(t, err)
		for _, d := range page.Items {
			assert.Equal(t, 1, d.CheckFailures, d.Name)
		}
		time.Sleep(2 * time.Minute) // idle polls
		cancel()
		require.NoError(t, <-done)
	})

	f := newFixture(t, func(d *Deps) { d.Domains = failingClaims{d.Domains} })
	r := newReconciler(t, f)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, r.Run(ctx), "a canceled context ends Run")
}

func TestReconcileConfig(t *testing.T) {
	t.Parallel()
	cfg := ReconcileConfig{}.WithDefaults()
	require.NoError(t, cfg.Validate())
	assert.Equal(t, DefaultReconcileActiveInterval, cfg.ActiveInterval)

	bad := []ReconcileConfig{
		{PollInterval: -1},
		{Lease: VerifyTimeout},
		{RetryMin: 2 * time.Hour, RetryMax: time.Hour},
		{RetryMax: 7 * time.Hour},
		{Concurrency: -1},
		{Concurrency: maxReconcileConcurrency + 1},
	}
	for _, c := range bad {
		require.ErrorIs(t, c.WithDefaults().Validate(), model.ErrInvalid, "%+v", c)
	}

	f := newFixture(t)
	_, err := f.svc.NewReconciler(ReconcileConfig{Lease: time.Second})
	require.ErrorIs(t, err, model.ErrInvalid)
	r := newReconciler(t, f)
	assert.Equal(t, cfg, r.Config())
	assert.Equal(t, time.Minute, r.Backoff(1))
	assert.Equal(t, 8*time.Minute, r.Backoff(4))
	assert.Equal(t, time.Hour, r.Backoff(7))
	assert.Equal(t, time.Hour, r.Backoff(100))

	noResolver := newFixture(t, func(d *Deps) { d.Resolver = nil })
	_, err = noResolver.svc.NewReconciler(ReconcileConfig{})
	require.ErrorIs(t, err, model.ErrUnavailable)
}
