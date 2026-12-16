package billingexport_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
	billingmemory "github.com/meghrazchi/concord/internal/billing/memory"
	"github.com/meghrazchi/concord/internal/core/billingexport"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

type fixedClock struct{ now time.Time }

func (c *fixedClock) Now() time.Time { return c.now }

// ledger is a ports.BillingStore over maps: usage per day is set by the
// test, the rest behaves like the contract says.
type ledger struct {
	ports.BillingStore // the payment state and event methods the exporter never calls
	mu                 sync.Mutex
	usage              map[model.BillingBalance]int64 // key: org and day only
	exports            map[string]model.BillingExport
	byDay              map[string][]model.BillingExport
	customers          map[model.OrgID]string
	failWrite          error
	syncs              int
}

func newLedger() *ledger {
	return &ledger{
		usage: map[model.BillingBalance]int64{}, exports: map[string]model.BillingExport{},
		byDay: map[string][]model.BillingExport{}, customers: map[model.OrgID]string{},
	}
}

func dayKey(org model.OrgID, day time.Time) string {
	return string(org) + "|" + day.Format(time.DateOnly)
}

func (l *ledger) setUsage(org model.OrgID, day time.Time, quantity int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.usage[model.BillingBalance{OrgID: org, Day: day}] = quantity
}

func (l *ledger) ListBillingBalances(_ context.Context, filter model.BillingBalanceFilter) ([]model.BillingBalance, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []model.BillingBalance
	for key, quantity := range l.usage {
		if key.Day.Before(filter.From) || key.Day.After(filter.To) {
			continue
		}
		balance := model.BillingBalance{OrgID: key.OrgID, Day: key.Day, Usage: quantity}
		for _, export := range l.byDay[dayKey(key.OrgID, key.Day)] {
			balance.Exported += export.Quantity
			balance.Revisions++
		}
		after := balance.OrgID > filter.AfterOrg || (balance.OrgID == filter.AfterOrg && balance.Day.After(filter.AfterDay))
		if after && (!filter.OnlyOpen || balance.Open() != 0) {
			out = append(out, balance)
		}
	}
	slices.SortFunc(out, func(a, b model.BillingBalance) int {
		if c := strings.Compare(string(a.OrgID), string(b.OrgID)); c != 0 {
			return c
		}
		return a.Day.Compare(b.Day)
	})
	return out[:min(len(out), filter.Limit)], nil
}

func (l *ledger) RecordBillingExport(_ context.Context, org model.OrgID, export model.BillingExport) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failWrite != nil {
		return false, l.failWrite
	}
	if _, dup := l.exports[export.IdempotencyKey]; dup {
		return false, nil
	}
	l.exports[export.IdempotencyKey] = export
	l.byDay[dayKey(org, export.Day)] = append(l.byDay[dayKey(org, export.Day)], export)
	return true, nil
}

func (l *ledger) GetBillingCustomer(_ context.Context, org model.OrgID) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if ref, ok := l.customers[org]; ok {
		return ref, nil
	}
	return "", model.ErrNotFound
}

func (l *ledger) SetBillingCustomer(_ context.Context, org model.OrgID, ref, _ string, _ time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.syncs++
	l.customers[org] = ref
	return nil
}

type orgs struct{ ports.OrganizationStore }

func (orgs) GetOrganization(_ context.Context, id model.OrgID) (model.Organization, error) {
	return model.Organization{ID: id, Name: "Org " + string(id)}, nil
}

var (
	// 2026-12-10 12:00 UTC: the 9th is the last closed day.
	now        = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	day9       = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	day8       = day9.AddDate(0, 0, -1)
	today      = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	orgA, orgB = model.OrgID("org_a"), model.OrgID("org_b")
)

type rig struct {
	exporter *billingexport.Exporter
	ledger   *ledger
	provider *billingmemory.Provider
	clock    *fixedClock
}

func newRig(t *testing.T, cfg billingexport.Config) *rig {
	t.Helper()
	harness := &rig{ledger: newLedger(), provider: billingmemory.New(), clock: &fixedClock{now: now}}
	var err error
	harness.exporter, err = billingexport.New(billingexport.Deps{
		Billing: harness.ledger, Organizations: orgs{}, Provider: harness.provider, Clock: harness.clock,
	}, cfg)
	require.NoError(t, err)
	return harness
}

func keys(records []billing.UsageRecord) []string {
	out := make([]string, 0, len(records))
	for _, record := range records {
		out = append(out, record.IdempotencyKey)
	}
	return out
}

func TestExportsClosedDaysOnceAndResumes(t *testing.T) {
	t.Parallel()
	harness := newRig(t, billingexport.Config{})
	harness.ledger.setUsage(orgA, day9, 40)
	harness.ledger.setUsage(orgA, day8, 10)
	harness.ledger.setUsage(orgB, day9, 7)
	harness.ledger.setUsage(orgA, today, 99) // the open day is never exported

	result, err := harness.exporter.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 3, result.Reported)
	assert.Equal(t, int64(57), result.Quantity)
	assert.Equal(t, []string{
		"org_a:2026-12-08:recipients_accepted:r1", "org_a:2026-12-09:recipients_accepted:r1", "org_b:2026-12-09:recipients_accepted:r1",
	}, keys(harness.provider.Reported()))
	assert.Equal(t, 2, harness.ledger.syncs, "one customer sync per organization")

	again, err := harness.exporter.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Zero(t, again.Reported, "a second pass finds nothing owed")
	assert.Len(t, harness.provider.Reported(), 3)
}

func TestLateUsageIsExportedAsACorrection(t *testing.T) {
	t.Parallel()
	harness := newRig(t, billingexport.Config{})
	harness.ledger.setUsage(orgA, day9, 40)
	_, err := harness.exporter.RunOnce(t.Context())
	require.NoError(t, err)

	harness.ledger.setUsage(orgA, day9, 45) // the aggregator caught up late
	result, err := harness.exporter.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(5), result.Quantity)
	reported := harness.provider.Reported()
	require.Len(t, reported, 2)
	assert.Equal(t, 2, reported[1].Revision)
	assert.Equal(t, int64(5), reported[1].Quantity, "only the difference is reported")
	assert.Equal(t, "org_a:2026-12-09:recipients_accepted:r2", reported[1].IdempotencyKey)
}

func TestGraceKeepsTheLatestDayOpen(t *testing.T) {
	t.Parallel()
	harness := newRig(t, billingexport.Config{Grace: 2 * time.Hour})
	harness.clock.now = time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC) // 1h after midnight, grace is 2h
	harness.ledger.setUsage(orgA, day9, 40)
	harness.ledger.setUsage(orgA, day8, 10)
	result, err := harness.exporter.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(10), result.Quantity, "the 9th is still open for late metering")

	harness.clock.now = time.Date(2026, 12, 10, 2, 0, 1, 0, time.UTC)
	result, err = harness.exporter.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(40), result.Quantity)
}

func TestProviderOutageLosesNothing(t *testing.T) {
	t.Parallel()
	harness := newRig(t, billingexport.Config{})
	harness.ledger.setUsage(orgA, day9, 40)
	harness.provider.FailWith(billing.ErrTemporary)
	result, err := harness.exporter.RunOnce(t.Context())
	require.Error(t, err)
	assert.Equal(t, 1, result.Failed)
	assert.Empty(t, harness.ledger.exports, "nothing is recorded that the provider did not take")

	harness.provider.FailWith(nil)
	result, err = harness.exporter.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, result.Reported)
}

func TestCrashBetweenProviderAndLedgerNeverDoubleReports(t *testing.T) {
	t.Parallel()
	harness := newRig(t, billingexport.Config{})
	harness.ledger.setUsage(orgA, day9, 40)
	harness.ledger.failWrite = errors.New("connection reset")
	_, err := harness.exporter.RunOnce(t.Context())
	require.Error(t, err)
	require.Len(t, harness.provider.Reported(), 1, "the provider took the record before the ledger failed")

	harness.ledger.failWrite = nil
	result, err := harness.exporter.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, result.Reported)
	assert.Len(t, harness.provider.Reported(), 1, "the provider deduplicated the repeated key")
	assert.Len(t, harness.ledger.exports, 1)
}

func TestOverexportedDayIsReportedNotChanged(t *testing.T) {
	t.Parallel()
	harness := newRig(t, billingexport.Config{})
	harness.ledger.setUsage(orgA, day9, 40)
	_, err := harness.exporter.RunOnce(t.Context())
	require.NoError(t, err)
	harness.ledger.setUsage(orgA, day9, 30) // usage_daily shrank: never happens, must not be "fixed" silently

	result, err := harness.exporter.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, result.Overexported)
	assert.Zero(t, result.Reported)
	report, err := harness.exporter.Reconcile(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(10), report.Overexported)
	assert.Equal(t, int64(333333), report.DriftPPM)
}

func TestProviderDownStopsThePass(t *testing.T) {
	t.Parallel()
	harness := newRig(t, billingexport.Config{BatchSize: 2})
	for i := range 6 {
		harness.ledger.setUsage(model.OrgID("org_"+string(rune('a'+i))), day9, 1)
	}
	harness.provider.FailWith(billing.ErrTemporary)
	result, err := harness.exporter.RunOnce(t.Context())
	require.Error(t, err)
	assert.Equal(t, 5, result.Failed, "the pass gives up after five consecutive failures")
}

func TestPagesThroughEveryBalance(t *testing.T) {
	t.Parallel()
	harness := newRig(t, billingexport.Config{BatchSize: 1})
	harness.ledger.setUsage(orgA, day8, 1)
	harness.ledger.setUsage(orgA, day9, 2)
	harness.ledger.setUsage(orgB, day9, 3)
	result, err := harness.exporter.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 3, result.Reported)
}

func TestReconcile(t *testing.T) {
	t.Parallel()
	harness := newRig(t, billingexport.Config{})
	harness.ledger.setUsage(orgA, day9, 900_000)
	harness.ledger.setUsage(orgB, day9, 100_000)
	_, err := harness.exporter.RunOnce(t.Context())
	require.NoError(t, err)

	report, err := harness.exporter.Reconcile(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, report.Days)
	assert.Equal(t, int64(1_000_000), report.Usage)
	assert.Equal(t, report.Usage, report.Exported)
	assert.Zero(t, report.DriftPPM)
	assert.Empty(t, report.Mismatches)

	harness.ledger.setUsage(orgA, day9, 900_500) // 500 recipients arrive after the pass
	report, err = harness.exporter.Reconcile(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(500), report.Unexported)
	assert.Equal(t, int64(499), report.DriftPPM, "500 of 1,000,500 recipients, rounded down")
	require.Len(t, report.Mismatches, 1)
	assert.Equal(t, orgA, report.Mismatches[0].OrgID)
}

func TestConfigAndDepsValidation(t *testing.T) {
	t.Parallel()
	good := billingexport.Deps{Billing: newLedger(), Organizations: orgs{}, Provider: billingmemory.New(), Clock: &fixedClock{now: now}}
	tests := []struct {
		name string
		deps billingexport.Deps
		cfg  billingexport.Config
	}{
		{"no store", billingexport.Deps{Organizations: orgs{}, Provider: good.Provider, Clock: good.Clock}, billingexport.Config{}},
		{"no provider", billingexport.Deps{Billing: good.Billing, Organizations: orgs{}, Clock: good.Clock}, billingexport.Config{}},
		{"interval too short", good, billingexport.Config{Interval: time.Second}},
		{"grace too long", good, billingexport.Config{Grace: 13 * time.Hour}},
		{"lookback too long", good, billingexport.Config{LookbackDays: 400}},
		{"batch too large", good, billingexport.Config{BatchSize: 5000}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := billingexport.New(tt.deps, tt.cfg)
			require.Error(t, err)
		})
	}
	exporter, err := billingexport.New(good, billingexport.Config{})
	require.NoError(t, err)
	assert.Equal(t, billingexport.DefaultLookbackDays, exporter.Config().LookbackDays)
}

func TestRunStopsWithTheContext(t *testing.T) {
	t.Parallel()
	harness := newRig(t, billingexport.Config{})
	harness.ledger.setUsage(orgA, day9, 5)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- harness.exporter.Run(ctx) }()
	require.Eventually(t, func() bool { return len(harness.provider.Reported()) == 1 }, 5*time.Second, 5*time.Millisecond)
	cancel()
	require.NoError(t, <-done)
}
