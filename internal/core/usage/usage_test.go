package usage_test

import (
	"context"
	"crypto/rand"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/core/usage"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var now = time.Date(2026, 12, 6, 15, 4, 5, 0, time.UTC)

func uuid7(t *testing.T) model.UUID {
	t.Helper()
	u, err := model.NewUUIDv7(now, rand.Reader)
	require.NoError(t, err)
	return u
}

type fixture struct {
	store *memory.Store
	clock *clock.Manual
	svc   *usage.Service
	org   model.OrgID
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{store: memory.New(), clock: clock.NewManual(now)}
	svc, err := usage.New(usage.Deps{Usage: f.store.Stores().Usage, Clock: f.clock})
	require.NoError(t, err)
	f.svc = svc
	f.org = f.newOrg(t)
	return f
}

func (f *fixture) newOrg(t *testing.T) model.OrgID {
	t.Helper()
	id := model.NewOrgID(uuid7(t))
	require.NoError(t, f.store.CreateOrganization(t.Context(), model.Organization{
		ID: id, Slug: string(id), Name: "Org", TrustTier: model.TrustVerified, CreatedAt: now,
	}))
	return id
}

// send stores a message created at at with one queued event per recipient.
func (f *fixture) send(t *testing.T, org model.OrgID, at time.Time, stream model.Stream, recipients int) {
	t.Helper()
	m := model.Message{
		ID: model.NewMessageID(uuid7(t)), OrgID: org, Stream: stream, From: "a@acme.example", SizeBytes: 10, CreatedAt: at,
	}
	require.NoError(t, f.store.CreateMessage(t.Context(), org, m))
	events := make([]model.Event, recipients)
	for i := range events {
		events[i] = model.Event{
			ID: model.NewEventID(uuid7(t)), OrgID: org, MessageID: m.ID, Type: model.EventQueued,
			Recipient: "r@example.org", OccurredAt: at,
		}
	}
	require.NoError(t, f.store.AppendEvents(t.Context(), org, events))
}

func (f *fixture) meter(t *testing.T) {
	t.Helper()
	for {
		r, err := f.store.MeterUsage(t.Context(), now, 1000)
		require.NoError(t, err)
		if r == (model.MeterResult{}) {
			return
		}
	}
}

func reader(org model.OrgID, scopes ...model.Scope) model.Principal {
	return model.Principal{OrgID: org, Scopes: scopes}
}

func day(s string) time.Time {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestNewRequiresDeps(t *testing.T) {
	t.Parallel()
	_, err := usage.New(usage.Deps{})
	require.Error(t, err)
	_, err = usage.NewAggregator(usage.AggregatorDeps{}, usage.AggregatorConfig{})
	require.Error(t, err)
}

func TestGetReportsTheRange(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	other := fixture.newOrg(t)
	fixture.send(t, fixture.org, day("2026-12-01").Add(time.Hour), model.StreamTransactional, 2)
	fixture.send(t, fixture.org, day("2026-12-06").Add(time.Hour), model.StreamTransactional, 3)
	fixture.send(t, fixture.org, day("2026-12-06").Add(2*time.Hour), model.StreamMarketing, 1)
	fixture.send(t, fixture.org, day("2026-10-01"), model.StreamTransactional, 9)
	fixture.send(t, other, day("2026-12-06"), model.StreamTransactional, 7)
	fixture.meter(t)
	principal := reader(fixture.org, model.ScopeUsageRead)

	report, err := fixture.svc.Get(t.Context(), principal, usage.Query{})
	require.NoError(t, err)
	assert.Equal(t, day("2026-11-07"), report.From, "30 days ending today by default")
	assert.Equal(t, day("2026-12-06"), report.To)
	require.Len(t, report.Days, 3)
	assert.Equal(t, model.UsageCounters{Messages: 3, Accepted: 6, SizeBytes: 30}, report.Totals)

	report, err = fixture.svc.Get(t.Context(), principal, usage.Query{StartDate: "2026-12-06", EndDate: "2026-12-06", Stream: model.StreamTransactional})
	require.NoError(t, err)
	require.Len(t, report.Days, 1)
	assert.Equal(t, int64(3), report.Totals.Accepted)
	assert.Equal(t, model.StreamTransactional, report.Stream)

	report, err = fixture.svc.Get(t.Context(), principal, usage.Query{EndDate: "2026-10-30"})
	require.NoError(t, err)
	assert.Equal(t, day("2026-10-01"), report.From)
	assert.Equal(t, int64(9), report.Totals.Accepted)
}

func TestGetRefusals(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	_, err := fixture.svc.Get(ctx, model.Principal{}, usage.Query{})
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = fixture.svc.Get(ctx, reader(fixture.org, model.ScopeSendTx), usage.Query{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	p := reader(fixture.org, model.ScopeUsageRead)
	for name, q := range map[string]usage.Query{
		"bad start":  {StartDate: "12/01/2026"},
		"bad end":    {EndDate: "2026-13-01"},
		"reversed":   {StartDate: "2026-12-02", EndDate: "2026-12-01"},
		"too long":   {StartDate: "2025-01-01", EndDate: "2026-12-01"},
		"bad stream": {Stream: "inbound"},
	} {
		_, err := fixture.svc.Get(ctx, p, q)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
}

func TestTotals(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.send(t, fixture.org, day("2026-11-30"), model.StreamTransactional, 5)
	fixture.send(t, fixture.org, day("2026-12-01"), model.StreamTransactional, 2)
	fixture.send(t, fixture.org, day("2026-12-06"), model.StreamTransactional, 3)
	fixture.send(t, fixture.org, day("2026-12-06"), model.StreamMarketing, 1)
	fixture.meter(t)
	got, err := fixture.svc.Totals(t.Context(), fixture.org, now)
	require.NoError(t, err)
	assert.Equal(t, day("2026-12-06"), got.Day)
	assert.Equal(t, int64(4), got.Today.Accepted)
	assert.Equal(t, int64(6), got.MonthToDate.Accepted, "November is not in the month")
	assert.Equal(t, int64(3), got.MonthToDate.Messages)

	broken, err := usage.New(usage.Deps{Usage: failingUsage{}, Clock: fixture.clock})
	require.NoError(t, err)
	_, err = broken.Totals(t.Context(), fixture.org, now)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = broken.Get(t.Context(), reader(fixture.org, model.ScopeUsageRead), usage.Query{})
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestPlanLimits(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	catalog, err := plan.Default()
	require.NoError(t, err)
	fixture.send(t, fixture.org, day("2026-12-06"), model.StreamTransactional, 3)
	fixture.send(t, fixture.org, day("2026-12-01"), model.StreamTransactional, 2)
	fixture.meter(t)
	principal := reader(fixture.org, model.ScopeUsageRead)

	_, err = fixture.svc.PlanLimits(t.Context(), principal)
	require.ErrorIs(t, err, model.ErrUnavailable, "plans are opt-in")

	fixture.svc.WithPlans(fixture.store.Stores().Organizations, catalog)
	legacy, err := fixture.svc.PlanLimits(t.Context(), principal)
	require.NoError(t, err)
	assert.Empty(t, legacy.Plan.Name, "an organization without a plan reports none")
	assert.Equal(t, int64(3), legacy.AcceptedToday)
	assert.Equal(t, int64(5), legacy.AcceptedMonthToDate)

	_, err = fixture.store.Stores().Organizations.SetOrganizationPlan(t.Context(), fixture.org, "growth")
	require.NoError(t, err)
	planned, err := fixture.svc.PlanLimits(t.Context(), principal)
	require.NoError(t, err)
	assert.Equal(t, "growth", planned.Plan.Name)
	assert.Equal(t, 100000, planned.Plan.DailySends)

	_, err = fixture.svc.PlanLimits(t.Context(), reader(fixture.org))
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = fixture.svc.PlanLimits(t.Context(), model.Principal{Scopes: []model.Scope{model.ScopeUsageRead}})
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestParseAndFormatDay(t *testing.T) {
	t.Parallel()
	d, err := usage.ParseDay("x", "2026-02-28")
	require.NoError(t, err)
	assert.Equal(t, "2026-02-28", usage.FormatDay(d))
	assert.True(t, model.IsUTCDay(d))
	_, err = usage.ParseDay("x", "2026-02-30")
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestAggregatorConfig(t *testing.T) {
	t.Parallel()
	cfg := usage.AggregatorConfig{}.WithDefaults()
	assert.Equal(t, usage.DefaultInterval, cfg.Interval)
	assert.Equal(t, usage.DefaultBatchSize, cfg.BatchSize)
	require.NoError(t, cfg.Validate())
	for _, bad := range []usage.AggregatorConfig{
		{Interval: time.Millisecond, BatchSize: 1},
		{Interval: time.Second, BatchSize: -1},
		{Interval: time.Second, BatchSize: ports.MaxMeterBatch + 1},
	} {
		require.ErrorIs(t, bad.Validate(), model.ErrInvalid)
	}
	f := newFixture(t)
	_, err := usage.NewAggregator(usage.AggregatorDeps{Usage: f.store, Clock: f.clock}, usage.AggregatorConfig{BatchSize: -1})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestAggregatorMetersAndRecordsMetrics(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	fixture := newFixture(t)
	fixture.send(t, fixture.org, now, model.StreamTransactional, 3)
	a, err := usage.NewAggregator(usage.AggregatorDeps{Usage: fixture.store, Clock: fixture.clock, Meter: meter}, usage.AggregatorConfig{BatchSize: 2})
	require.NoError(t, err)
	assert.Equal(t, 2, a.Config().BatchSize)
	r, err := a.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, model.MeterResult{Messages: 1, Events: 2}, r)
	r, err = a.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, model.MeterResult{Events: 1}, r)

	failing, err := usage.NewAggregator(usage.AggregatorDeps{Usage: failingUsage{}, Clock: fixture.clock, Meter: meter}, usage.AggregatorConfig{})
	require.NoError(t, err)
	_, err = failing.RunOnce(t.Context())
	require.ErrorIs(t, err, model.ErrUnavailable)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	sums := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			s, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range s.DataPoints {
				sums[m.Name] += dp.Value
				for _, kv := range dp.Attributes.ToSlice() {
					assert.NotEqual(t, "org_id", string(kv.Key), "%s: no organization label", m.Name)
				}
			}
		}
	}
	assert.Equal(t, int64(4), sums["concord_usage_metered_total"])
	assert.Equal(t, int64(1), sums["concord_usage_meter_failures_total"])
}

type failingUsage struct{ ports.UsageStore }

func (failingUsage) ListUsage(context.Context, model.OrgID, model.UsageFilter) ([]model.UsageDay, error) {
	return nil, model.ErrUnavailable
}

func (failingUsage) MeterUsage(context.Context, time.Time, int) (model.MeterResult, error) {
	return model.MeterResult{}, model.ErrUnavailable
}

// countingUsage counts passes and fails the first one.
type countingUsage struct {
	ports.UsageStore
	passes atomic.Int64
}

func (c *countingUsage) MeterUsage(ctx context.Context, now time.Time, limit int) (model.MeterResult, error) {
	if c.passes.Add(1) == 1 {
		return model.MeterResult{}, errors.New("boom")
	}
	return c.UsageStore.MeterUsage(ctx, now, limit)
}

func TestAggregatorRunDrainsBacklogThenWaits(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newFixture(t)
		fixture.send(t, fixture.org, now, model.StreamTransactional, 5)
		store := &countingUsage{UsageStore: fixture.store}
		a, err := usage.NewAggregator(usage.AggregatorDeps{Usage: store, Clock: fixture.clock}, usage.AggregatorConfig{
			Interval: time.Minute, BatchSize: 2,
		})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- a.Run(ctx) }()
		synctest.Wait()
		assert.Equal(t, int64(1), store.passes.Load(), "the failed pass waits for the interval")
		time.Sleep(time.Minute)
		synctest.Wait()
		// 5 events in batches of 2: full, full, then a short pass.
		assert.Equal(t, int64(4), store.passes.Load())
		r, err := fixture.svc.Get(t.Context(), reader(fixture.org, model.ScopeUsageRead), usage.Query{})
		require.NoError(t, err)
		assert.Equal(t, int64(5), r.Totals.Accepted)
		cancel()
		require.NoError(t, <-done)
	})
}

// fixedSettings answers each key with one value, standing for the settings
// catalog with overrides in force.
type fixedSettings map[string]int64

func (f fixedSettings) Effective(_ context.Context, _ model.Organization, key string) (settings.Effective, error) {
	return settings.Effective{Value: f[key]}, nil
}

type mailboxCount int

func (c mailboxCount) CountMailboxes(context.Context, model.OrgID) (int, error) { return int(c), nil }

func TestPlanLimitsReportsTheLimitsInForce(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	catalog, err := plan.Default()
	require.NoError(t, err)
	_, err = fixture.store.Stores().Organizations.SetOrganizationPlan(t.Context(), fixture.org, "growth")
	require.NoError(t, err)
	fixture.svc.WithPlans(fixture.store.Stores().Organizations, catalog).WithLimits(fixedSettings{
		settings.KeyDailyQuota: 70, settings.KeyMCPHourlyBudget: 7,
		settings.KeyMailboxCount: 4, settings.KeyMailboxStorageBytes: 4096,
	}, mailboxCount(2))

	report, err := fixture.svc.PlanLimits(t.Context(), reader(fixture.org, model.ScopeUsageRead))

	require.NoError(t, err)
	assert.Equal(t, 70, report.Plan.DailySends)
	assert.Equal(t, 7, report.Plan.MCPHourlyBudget)
	assert.Equal(t, 4, report.Plan.Mailboxes)
	assert.EqualValues(t, 4096, report.Plan.StorageBytes)
	assert.Equal(t, 2, report.MailboxesUsed)
}
