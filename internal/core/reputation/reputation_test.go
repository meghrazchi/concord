package reputation_test

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	repmemory "github.com/meghrazchi/concord/internal/core/repstore/memory"
	"github.com/meghrazchi/concord/internal/core/reputation"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var startTime = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

const (
	orgID model.OrgID    = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2V"
	domID model.DomainID = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2V"
	tx                   = model.StreamTransactional
)

type recEvents struct {
	mu      sync.Mutex
	changes []model.BreakerChange
	err     error
}

func (r *recEvents) BreakerChanged(_ context.Context, _ ports.Stores, c model.BreakerChange) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.changes = append(r.changes, c)
	return nil
}

func (r *recEvents) states() []model.BreakerState {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]model.BreakerState, 0, len(r.changes))
	for i := range r.changes {
		out = append(out, r.changes[i].Breaker.State)
	}
	return out
}

type fixture struct {
	clk    *clock.Manual
	rep    *repmemory.Store
	db     *memory.Store
	events *recEvents
	reader *sdkmetric.ManualReader
	svc    *reputation.Service
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	fixture := &fixture{
		clk: clock.NewManual(startTime), rep: repmemory.New(), db: memory.New(), events: &recEvents{},
		reader: sdkmetric.NewManualReader(),
	}
	ctx := t.Context()
	require.NoError(t, fixture.db.CreateOrganization(ctx, model.Organization{
		ID: orgID, Slug: "acme", TrustTier: model.TrustVerified, DailySendQuota: 100, CreatedAt: startTime,
	}))
	require.NoError(t, fixture.db.CreateDomain(ctx, orgID, model.Domain{
		ID: domID, OrgID: orgID, Name: "acme.com", Status: model.DomainActive, CreatedAt: startTime,
	}))
	fixture.svc = fixture.service(t)
	return fixture
}

func (f *fixture) service(t *testing.T) *reputation.Service {
	t.Helper()
	svc, err := reputation.New(reputation.Deps{
		Store: f.rep, Tx: f.db, Events: f.events, Domains: f.db, IDs: idgen.New(f.clk), Clock: f.clk,
		Logger: slog.New(slog.DiscardHandler),
		Meter:  sdkmetric.NewMeterProvider(sdkmetric.WithReader(f.reader)).Meter("test"),
	}, reputation.Config{})
	require.NoError(t, err)
	return svc
}

// serviceOver is a replica over store (no events, no metrics).
func (f *fixture) serviceOver(t *testing.T, store ports.ReputationStore) *reputation.Service {
	t.Helper()
	svc, err := reputation.New(reputation.Deps{
		Store: store, Tx: f.db, Domains: f.db, IDs: idgen.New(f.clk), Clock: f.clk, Logger: slog.New(slog.DiscardHandler),
	}, reputation.Config{})
	require.NoError(t, err)
	return svc
}

func (f *fixture) observe(t *testing.T, c model.OutcomeCounts) {
	t.Helper()
	require.NoError(t, f.svc.Observe(t.Context(), []reputation.Observation{
		{OrgID: orgID, DomainID: domID, Stream: tx, Pool: model.PoolTx, Counts: c},
	}))
}

func (f *fixture) breaker(t *testing.T, s model.ReputationSubject) model.Breaker {
	t.Helper()
	b, err := f.rep.GetBreaker(t.Context(), s)
	require.NoError(t, err)
	return b
}

func (f *fixture) actions(t *testing.T) []string {
	t.Helper()
	page, err := f.db.ListAudit(t.Context(), orgID, model.AuditFilter{}, model.PageRequest{Size: 100})
	require.NoError(t, err)
	var out []string
	for i := len(page.Items) - 1; i >= 0; i-- {
		out = append(out, page.Items[i].Action+"/"+page.Items[i].ResultReason)
	}
	return out
}

func orgSubj() model.ReputationSubject { return model.OrgSubject(orgID, tx) }

func bounces(attempts, hard int64) model.OutcomeCounts {
	return model.OutcomeCounts{Delivered: attempts - hard, Bounced: hard, HardBounced: hard}
}

func TestNewValidates(t *testing.T) {
	t.Parallel()
	_, err := reputation.New(reputation.Deps{}, reputation.Config{})
	require.Error(t, err)
	f := newFixture(t)
	_, err = reputation.New(reputation.Deps{
		Store: f.rep, Tx: f.db, IDs: idgen.New(f.clk), Clock: f.clk, Logger: slog.New(slog.DiscardHandler),
	}, reputation.Config{BounceWarn: 0.5, BounceTrip: 0.1})
	require.Error(t, err)
	assert.InDelta(t, reputation.DefaultBounceTrip, f.svc.Config().BounceTrip, 1e-12)
}

func TestConfigValidate(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]reputation.Config{
		"short window":   {ShortWindow: 2 * time.Hour},
		"long window":    {LongWindow: 72 * time.Hour},
		"bounce":         {BounceWarn: 0.05, BounceTrip: 0.04},
		"bounce one":     {BounceTrip: 1},
		"complaint":      {ComplaintWarn: 0.01, ComplaintTrip: 0.001},
		"cooldown":       {Cooldown: 48 * time.Hour},
		"multiplier":     {AnomalyMultiplier: 0.5},
		"baseline hours": {BaselineHours: 200},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Error(t, cfg.Validate())
		})
	}
	require.NoError(t, reputation.Config{}.Validate())
}

func TestJudgeThresholds(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		counts model.OutcomeCounts
		state  model.BreakerState
		cause  model.BreakerCause
	}{
		{"clean", bounces(1000, 0), model.BreakerClosed, ""},
		{"below min attempts", bounces(99, 50), model.BreakerClosed, ""},
		{"below min events", model.OutcomeCounts{Delivered: 48, Bounced: 2, HardBounced: 2}, model.BreakerClosed, ""},
		{"bounce warn", bounces(1000, 30), model.BreakerWarning, model.CauseHardBounceRate},
		{"bounce at trip is warn", bounces(1000, 40), model.BreakerWarning, model.CauseHardBounceRate},
		{"bounce trip", bounces(1000, 41), model.BreakerOpen, model.CauseHardBounceRate},
		{"soft bounces never trip", model.OutcomeCounts{Delivered: 900, Bounced: 100}, model.BreakerClosed, ""},
		{"complaints below min delivered", model.OutcomeCounts{Delivered: 999, Complained: 5}, model.BreakerClosed, ""},
		{"complaint warn", model.OutcomeCounts{Delivered: 10000, Complained: 6}, model.BreakerWarning, model.CauseComplaintRate},
		{"complaint trip", model.OutcomeCounts{Delivered: 10000, Complained: 9}, model.BreakerOpen, model.CauseComplaintRate},
		{
			"complaint trip outweighs bounce trip",
			model.OutcomeCounts{Delivered: 10000, Bounced: 500, HardBounced: 500, Complained: 9},
			model.BreakerOpen, model.CauseComplaintRate,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.observe(t, tc.counts)
			for _, s := range []model.ReputationSubject{orgSubj(), model.DomainSubject(orgID, domID, tx)} {
				b := f.breaker(t, s)
				assert.Equal(t, tc.state, b.State, s.Key())
				assert.Equal(t, tc.cause, b.Cause, s.Key())
			}
		})
	}
}

func TestTripAuditsMetersAndPublishes(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.observe(t, bounces(200, 10))
	breaker := fixture.breaker(t, orgSubj())
	assert.Equal(t, model.BreakerOpen, breaker.State)
	assert.Equal(t, startTime.Add(time.Hour), breaker.CooldownUntil)
	assert.Equal(t, 1, breaker.Trips)
	assert.False(t, breaker.ReviewRequired)
	assert.True(t, breaker.Paused(startTime))
	assert.ElementsMatch(t, []string{
		"circuit_breaker.organization.tripped/SENDING_PAUSED", "circuit_breaker.domain.tripped/SENDING_PAUSED",
	}, fixture.actions(t))
	require.Len(t, fixture.events.changes, 2)
	assert.Equal(t, model.BreakerClosed, fixture.events.changes[0].From)

	var rm metricdata.ResourceMetrics
	require.NoError(t, fixture.reader.Collect(t.Context(), &rm))
	seen := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			seen[m.Name] = true
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue // the domain rate histograms, TestDomainRatesAreRecordedWithoutTenantLabels
			}
			for _, dp := range sum.DataPoints {
				_, hasOrg := dp.Attributes.Value("org_id")
				assert.False(t, hasOrg, m.Name)
			}
		}
	}
	assert.True(t, seen["concord_reputation_breaker_transitions_total"])
	assert.True(t, seen["concord_reputation_outcomes_total"])

	// Results of mail sent before the trip do not move an open breaker.
	fixture.observe(t, bounces(200, 100))
	assert.Equal(t, breaker.Version, fixture.breaker(t, orgSubj()).Version)
}

// histogram returns the data points of the float histogram name.
func (f *fixture) histogram(t *testing.T, name string) []metricdata.HistogramDataPoint[float64] {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, f.reader.Collect(t.Context(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				h, ok := m.Data.(metricdata.Histogram[float64])
				require.True(t, ok, name)
				return h.DataPoints
			}
		}
	}
	return nil
}

func TestDomainRatesAreRecordedWithoutTenantLabels(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.observe(t, model.OutcomeCounts{Delivered: 50, Bounced: 1, HardBounced: 1})
	assert.Empty(t, fixture.histogram(t, "concord_domain_hard_bounce_ratio_24h"), "below the minimum attempts nothing is recorded")

	fixture.observe(t, bounces(149, 1)) // 200 attempts, 2 hard bounces in 24 h
	bounce := fixture.histogram(t, "concord_domain_hard_bounce_ratio_24h")
	require.Len(t, bounce, 1)
	assert.Equal(t, uint64(1), bounce[0].Count, "one judgment of the domain stream (the organization's is not a domain)")
	assert.InDelta(t, 0.01, bounce[0].Sum, 1e-9)
	assert.Equal(t, []attribute.KeyValue{attribute.String("stream", "transactional")}, bounce[0].Attributes.ToSlice())
	assert.Contains(t, bounce[0].Bounds, 0.04, "the 4% trip threshold has a bucket")
	assert.Empty(t, fixture.histogram(t, "concord_domain_complaint_ratio_24h"), "below the minimum deliveries")

	fixture.observe(t, model.OutcomeCounts{Delivered: 2000, Complained: 1})
	complaint := fixture.histogram(t, "concord_domain_complaint_ratio_24h")
	require.Len(t, complaint, 1)
	assert.InDelta(t, 1.0/2198, complaint[0].Sum, 1e-9)
	assert.Contains(t, complaint[0].Bounds, 0.0008, "the 0.08% trip threshold has a bucket")
	assert.Equal(t, uint64(2), fixture.histogram(t, "concord_domain_hard_bounce_ratio_24h")[0].Count, "judged again")
}

func TestWarningClears(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.observe(t, bounces(200, 6))
	assert.Equal(t, model.BreakerWarning, f.breaker(t, orgSubj()).State)
	f.clk.Advance(10 * time.Minute)
	f.observe(t, bounces(1000, 0))
	assert.Equal(t, model.BreakerClosed, f.breaker(t, orgSubj()).State)
	assert.Equal(t, []model.BreakerState{
		model.BreakerWarning, model.BreakerWarning, model.BreakerClosed, model.BreakerClosed,
	}, f.events.states())
}

func TestHalfOpenRecovers(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.observe(t, bounces(200, 10))
	ctx := t.Context()

	n, err := fixture.svc.Sweep(ctx, 10)
	require.NoError(t, err)
	assert.Zero(t, n, "nothing is due during the cool-down")

	fixture.clk.Advance(time.Hour)
	n, err = fixture.svc.Sweep(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	b := fixture.breaker(t, orgSubj())
	assert.Equal(t, model.BreakerHalfOpen, b.State)
	assert.True(t, b.Throttled(fixture.clk.Now()))

	fixture.observe(t, bounces(100, 1))
	assert.Equal(t, model.BreakerHalfOpen, fixture.breaker(t, orgSubj()).State, "probe still collecting")
	assert.Equal(t, int64(100), fixture.breaker(t, orgSubj()).Probe.Attempts())
	fixture.observe(t, bounces(100, 1))
	b = fixture.breaker(t, orgSubj())
	assert.Equal(t, model.BreakerClosed, b.State)
	assert.Equal(t, 1, b.Trips, "the trip history stays")
	assert.Contains(t, fixture.actions(t), "circuit_breaker.organization.half_open/OK")
	assert.Contains(t, fixture.actions(t), "circuit_breaker.organization.closed/OK")
}

func TestHalfOpenClosesAfterMaxDuration(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.observe(t, bounces(200, 10))
	f.clk.Advance(time.Hour)
	_, err := f.svc.Sweep(t.Context(), 10)
	require.NoError(t, err)
	f.clk.Advance(24 * time.Hour)
	require.NoError(t, f.svc.Evaluate(t.Context(), orgSubj(), model.OutcomeCounts{}))
	assert.Equal(t, model.BreakerClosed, f.breaker(t, orgSubj()).State)
}

func TestRetripsDoubleCooldownThenRequireReview(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	fixture.observe(t, bounces(200, 10))
	for trip, cool := range []time.Duration{2 * time.Hour, 4 * time.Hour} {
		fixture.clk.Advance(fixture.breaker(t, orgSubj()).CooldownUntil.Sub(fixture.clk.Now()))
		_, err := fixture.svc.Sweep(ctx, 10)
		require.NoError(t, err)
		require.Equal(t, model.BreakerHalfOpen, fixture.breaker(t, orgSubj()).State)
		fixture.observe(t, bounces(30, 5))
		b := fixture.breaker(t, orgSubj())
		require.Equal(t, model.BreakerOpen, b.State)
		assert.Equal(t, trip+2, b.Trips)
		assert.Equal(t, fixture.clk.Now().Add(cool), b.CooldownUntil)
		assert.Equal(t, trip == 1, b.ReviewRequired)
	}
	fixture.clk.Advance(48 * time.Hour)
	n, err := fixture.svc.Sweep(ctx, 10)
	require.NoError(t, err)
	assert.Zero(t, n, "a breaker held for review is never swept")
	assert.True(t, fixture.breaker(t, orgSubj()).Paused(fixture.clk.Now()))

	b, err := fixture.svc.Reset(ctx, orgSubj(), 0)
	require.NoError(t, err)
	assert.Equal(t, model.BreakerClosed, b.State)
	assert.Equal(t, model.CauseOperator, b.Cause)
	assert.Zero(t, b.Trips)
	assert.Contains(t, fixture.actions(t), "circuit_breaker.organization.reset/OK")
}

func TestTripMemoryDecays(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.observe(t, bounces(200, 10))
	fixture.clk.Advance(time.Hour)
	_, err := fixture.svc.Sweep(t.Context(), 10)
	require.NoError(t, err)
	fixture.clk.Advance(8 * 24 * time.Hour)
	require.NoError(t, fixture.svc.Evaluate(t.Context(), orgSubj(), model.OutcomeCounts{}))
	require.Equal(t, model.BreakerClosed, fixture.breaker(t, orgSubj()).State)
	fixture.observe(t, bounces(200, 10))
	b := fixture.breaker(t, orgSubj())
	assert.Equal(t, 1, b.Trips)
	assert.Equal(t, fixture.clk.Now().Add(time.Hour), b.CooldownUntil)
}

func TestTwoReplicasShareState(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	firstReplica, secondReplica := fixture.svc, fixture.serviceOver(t, fixture.rep)
	ctx := t.Context()

	got, err := secondReplica.Breaker(ctx, orgSubj())
	require.NoError(t, err)
	assert.Equal(t, model.BreakerClosed, got.State)

	fixture.observe(t, bounces(200, 10)) // replica a trips
	got, err = secondReplica.Breaker(ctx, orgSubj())
	require.NoError(t, err)
	assert.Equal(t, model.BreakerClosed, got.State, "b trusts its cache for CacheTTL")
	fixture.clk.Advance(reputation.DefaultCacheTTL)
	got, err = secondReplica.Breaker(ctx, orgSubj())
	require.NoError(t, err)
	assert.Equal(t, model.BreakerOpen, got.State)

	fixture.clk.Advance(time.Hour)
	var wg sync.WaitGroup
	for _, s := range []*reputation.Service{firstReplica, secondReplica, firstReplica, secondReplica} {
		wg.Go(func() {
			_, err := s.Sweep(ctx, 10)
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	halfOpen := 0
	for _, act := range fixture.actions(t) {
		if act == "circuit_breaker.organization.half_open/OK" {
			halfOpen++
		}
	}
	assert.Equal(t, 1, halfOpen, "exactly one replica records the move")
}

func TestFailsClosed(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.rep.SetUnavailable(true)
	ctx := t.Context()
	_, err := fixture.svc.Breaker(ctx, orgSubj())
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = fixture.svc.AdmitVolume(ctx, orgID, 1)
	require.ErrorIs(t, err, model.ErrUnavailable)
	err = fixture.svc.Observe(ctx, []reputation.Observation{{OrgID: orgID, DomainID: domID, Stream: tx, Counts: bounces(10, 1)}})
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = fixture.svc.Sweep(ctx, 10)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = fixture.svc.Reset(ctx, orgSubj(), 0)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = fixture.svc.Status(ctx, model.Principal{OrgID: orgID, Scopes: []model.Scope{model.ScopeAnalyticsRead}})
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestSweepReportsEvaluateFailure(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.observe(t, bounces(200, 10))
	f.clk.Advance(time.Hour)
	svc := f.serviceOver(t, &flakyStore{ReputationStore: f.rep, failGet: true})
	n, err := svc.Sweep(t.Context(), 10)
	require.Error(t, err)
	assert.Equal(t, 2, n)
}

func TestContendedSwapGivesUp(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	svc := f.serviceOver(t, &flakyStore{ReputationStore: f.rep, loseSwap: true})
	_, err := svc.Reset(t.Context(), orgSubj(), 0)
	require.Error(t, err)
}

func TestAuditFailureIsLogged(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.events.err = model.ErrUnavailable
	f.observe(t, bounces(200, 10))
	assert.Equal(t, model.BreakerOpen, f.breaker(t, orgSubj()).State, "the breaker trips even if the audit fails")
	assert.Empty(t, f.actions(t), "the audit and webhook commit together")
}

func TestResetValidates(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, err := f.svc.Reset(t.Context(), model.PoolSubject(model.PoolTx), 0)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = f.svc.Reset(t.Context(), model.ReputationSubject{}, 0)
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestObserveSkipsEmpty(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	require.NoError(t, f.svc.Observe(t.Context(), []reputation.Observation{
		{OrgID: orgID, Stream: tx, Counts: model.OutcomeCounts{}},
		{OrgID: orgID, Stream: tx, Counts: bounces(10, 1)},
	}))
	c, err := f.rep.Counts(t.Context(), orgSubj(), startTime, time.Hour)
	require.NoError(t, err)
	assert.Equal(t, int64(10), c.Attempts())
	c, err = f.rep.Counts(t.Context(), model.PoolSubject(model.PoolTx), startTime, time.Hour)
	require.NoError(t, err)
	assert.True(t, c.IsZero(), "no pool, no pool counters")
}

// flakyStore makes chosen calls fail.
type flakyStore struct {
	ports.ReputationStore
	failGet     bool
	loseSwap    bool
	failList    bool
	failVolumes bool
}

func (s *flakyStore) HourlyVolumes(ctx context.Context, org model.OrgID, from, to time.Time) ([]int64, error) {
	if s.failVolumes {
		return nil, model.ErrUnavailable
	}
	return s.ReputationStore.HourlyVolumes(ctx, org, from, to)
}

func (s *flakyStore) GetBreaker(ctx context.Context, subj model.ReputationSubject) (model.Breaker, error) {
	if s.failGet {
		return model.Breaker{}, model.ErrUnavailable
	}
	return s.ReputationStore.GetBreaker(ctx, subj)
}

func (s *flakyStore) SwapBreaker(ctx context.Context, b model.Breaker) (model.Breaker, bool, error) {
	if s.loseSwap {
		cur, err := s.ReputationStore.GetBreaker(ctx, b.Subject)
		return cur, false, err
	}
	return s.ReputationStore.SwapBreaker(ctx, b)
}

func (s *flakyStore) Counts(ctx context.Context, subj model.ReputationSubject, now time.Time, w time.Duration) (model.OutcomeCounts, error) {
	if s.failList {
		return model.OutcomeCounts{}, model.ErrUnavailable
	}
	return s.ReputationStore.Counts(ctx, subj, now, w)
}
