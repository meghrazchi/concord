package reputation_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/reputation"
)

const inventoryJSON = `{
  "schedule": {"daily_caps": [10, 20, 40]},
  "ips": [
    {"ip": "192.0.2.10", "pool": "tx", "hostname": "tx1.mta.example.net"},
    {"ip": "192.0.2.11", "pool": "tx", "hostname": "tx2.mta.example.net"},
    {"ip": "192.0.2.20", "pool": "mkt", "hostname": "mkt1.mta.example.net", "status": "active"},
    {"ip": "2001:db8::30", "pool": "probation", "hostname": "pr1.mta.example.net", "status": "paused"}
  ]
}`

func TestParseInventory(t *testing.T) {
	t.Parallel()
	ips, schedule, err := reputation.ParseInventory(strings.NewReader(inventoryJSON))
	require.NoError(t, err)
	assert.Equal(t, []int{10, 20, 40}, schedule.DailyCaps)
	require.Len(t, ips, 4)
	assert.Equal(t, model.EgressWarming, ips[0].Status)
	assert.Equal(t, model.EgressActive, ips[2].Status)
	assert.Equal(t, "2001:db8::30", ips[3].IP.String())

	_, schedule, err = reputation.ParseInventory(strings.NewReader(`{"ips": []}`))
	require.NoError(t, err)
	assert.Equal(t, model.DefaultWarmupSchedule(), schedule)

	for name, doc := range map[string]string{
		"not json":           `{`,
		"unknown field":      `{"ips": [], "extra": 1}`,
		"bad schedule":       `{"schedule": {"daily_caps": [10, 5]}, "ips": []}`,
		"empty schedule":     `{"schedule": {"daily_caps": []}, "ips": []}`,
		"bad ip":             `{"ips": [{"ip": "nope", "pool": "tx", "hostname": "a.example.net"}]}`,
		"bad pool":           `{"ips": [{"ip": "192.0.2.1", "pool": "gold", "hostname": "a.example.net"}]}`,
		"bad status":         `{"ips": [{"ip": "192.0.2.1", "pool": "tx", "hostname": "a.example.net", "status": "hot"}]}`,
		"duplicate ip":       `{"ips": [{"ip": "192.0.2.1", "pool": "tx", "hostname": "a.example.net"}, {"ip": "192.0.2.1", "pool": "tx", "hostname": "b.example.net"}]}`,
		"duplicate hostname": `{"ips": [{"ip": "192.0.2.1", "pool": "tx", "hostname": "a.example.net"}, {"ip": "192.0.2.2", "pool": "tx", "hostname": "a.example.net"}]}`,
		"too large":          `{"ips": [` + strings.Repeat(" ", 1<<20) + `]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, _, err := reputation.ParseInventory(strings.NewReader(doc))
			require.ErrorIs(t, err, model.ErrInvalid)
		})
	}
}

type warmFixture struct {
	*fixture
	w *reputation.Warmup
}

func newWarmup(t *testing.T) *warmFixture {
	t.Helper()
	f := newFixture(t)
	ips, schedule, err := reputation.ParseInventory(strings.NewReader(inventoryJSON))
	require.NoError(t, err)
	w, err := reputation.NewWarmup(f.db, f.svc, schedule)
	require.NoError(t, err)
	assert.Equal(t, schedule, w.Schedule())
	assert.Nil(t, w.IPs())
	require.NoError(t, w.Sync(t.Context(), ips))
	return &warmFixture{fixture: f, w: w}
}

func (f *warmFixture) dailyCap(t *testing.T, pool string) (int, bool) {
	t.Helper()
	c, limited, err := f.w.DailyCap(t.Context(), pool)
	require.NoError(t, err)
	return c, limited
}

func (f *warmFixture) ip(t *testing.T, addr string) model.EgressIP {
	t.Helper()
	ips := f.w.IPs()
	for i := range ips {
		if ips[i].IP.String() == addr {
			return ips[i]
		}
	}
	t.Fatalf("no IP %s", addr)
	return model.EgressIP{}
}

func TestNewWarmupValidates(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, err := reputation.NewWarmup(nil, f.svc, model.DefaultWarmupSchedule())
	require.Error(t, err)
	_, err = reputation.NewWarmup(f.db, f.svc, model.WarmupSchedule{})
	require.Error(t, err)
}

func TestWarmupCaps(t *testing.T) {
	t.Parallel()
	fixture := newWarmup(t)
	c, limited := fixture.dailyCap(t, model.PoolTx)
	assert.True(t, limited)
	assert.Equal(t, 20, c, "two warming IPs at stage 0")
	_, limited = fixture.dailyCap(t, model.PoolMkt)
	assert.False(t, limited, "a pool with a warm IP is shaped by KumoMTA")
	c, limited = fixture.dailyCap(t, model.PoolProbation)
	assert.True(t, limited)
	assert.Zero(t, c, "no IP of the pool may send")
	_, limited = fixture.dailyCap(t, "ded_org_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
	assert.False(t, limited, "unmanaged pool")
	ip := fixture.ip(t, "192.0.2.10")
	assert.Equal(t, startTime, ip.WarmupStartedAt)
	assert.Equal(t, model.Day(startTime), ip.StageDay)
	assert.Equal(t, 3, fixture.ip(t, "192.0.2.20").WarmupStage)
}

func dayOutcomes(t *testing.T, f *warmFixture, c model.OutcomeCounts) {
	t.Helper()
	require.NoError(t, f.rep.AddOutcomes(t.Context(), model.PoolSubject(model.PoolTx), f.clk.Now(), c))
}

func TestWarmupDecisions(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		day     model.OutcomeCounts
		verdict model.WarmupVerdict
		stage   int
	}{
		{"clean day advances", bounces(200, 1), model.WarmupAdvance, 1},
		{"too little traffic holds", bounces(50, 0), model.WarmupHold, 0},
		{"bounce warning holds", bounces(200, 5), model.WarmupHold, 0},
		{"deferrals hold", model.OutcomeCounts{Delivered: 200, Deferred: 20}, model.WarmupHold, 0},
		{"bounce trip backs off (not below 0)", bounces(200, 20), model.WarmupBackOff, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture := newWarmup(t)
			ctx := t.Context()
			dayOutcomes(t, fixture, tc.day)
			n, err := fixture.w.Decide(ctx)
			require.NoError(t, err)
			assert.Zero(t, n, "today was not judged yet")

			fixture.clk.Advance(14 * time.Hour) // the next UTC day
			n, err = fixture.w.Decide(ctx)
			require.NoError(t, err)
			assert.Equal(t, 2, n)
			ip := fixture.ip(t, "192.0.2.10")
			assert.Equal(t, tc.stage, ip.WarmupStage)
			d, ok := fixture.db.WarmupHistory(ip.ID, model.Day(fixture.clk.Now()).Unix())
			require.True(t, ok)
			assert.Equal(t, tc.verdict, d.Verdict)
			assert.Equal(t, tc.day, d.Outcomes)

			n, err = fixture.w.Decide(ctx)
			require.NoError(t, err)
			assert.Zero(t, n, "one decision per day")
		})
	}
}

func TestWarmupCompletes(t *testing.T) {
	t.Parallel()
	fixture := newWarmup(t)
	for day := range 3 {
		dayOutcomes(t, fixture, bounces(1000, 0))
		fixture.clk.Advance(24 * time.Hour)
		_, err := fixture.w.Decide(t.Context())
		require.NoError(t, err)
		c, limited := fixture.dailyCap(t, model.PoolTx)
		if day < 2 {
			assert.True(t, limited)
			assert.Equal(t, 2*[]int{20, 40}[day], c)
		} else {
			assert.False(t, limited, "warm after the last stage")
		}
	}
	assert.Equal(t, model.EgressActive, fixture.ip(t, "192.0.2.10").Status)
}

func TestWarmupBacksOff(t *testing.T) {
	t.Parallel()
	f := newWarmup(t)
	dayOutcomes(t, f, bounces(1000, 0))
	f.clk.Advance(24 * time.Hour)
	_, err := f.w.Decide(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, f.ip(t, "192.0.2.10").WarmupStage)
	dayOutcomes(t, f, model.OutcomeCounts{Delivered: 10000, Complained: 10})
	f.clk.Advance(24 * time.Hour)
	_, err = f.w.Decide(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 0, f.ip(t, "192.0.2.10").WarmupStage)
}

func TestWarmupSync(t *testing.T) {
	t.Parallel()
	fixture := newWarmup(t)
	ctx := t.Context()
	declared, _, err := reputation.ParseInventory(strings.NewReader(inventoryJSON))
	require.NoError(t, err)
	require.NoError(t, fixture.w.Sync(ctx, declared), "idempotent")
	before := fixture.ip(t, "192.0.2.10")

	// Drop one IP, pause one, resume the paused one as warming.
	next := []model.EgressIP{declared[0], declared[2], declared[3]}
	next[0].Status = model.EgressPaused
	next[2].Status = model.EgressWarming
	fixture.clk.Advance(time.Hour)
	require.NoError(t, fixture.w.Sync(ctx, next))
	assert.Equal(t, model.EgressPaused, fixture.ip(t, "192.0.2.10").Status)
	assert.Equal(t, before.ID, fixture.ip(t, "192.0.2.10").ID)
	assert.Equal(t, model.EgressRetired, fixture.ip(t, "192.0.2.11").Status)
	pr := fixture.ip(t, "2001:db8::30")
	assert.Equal(t, model.EgressWarming, pr.Status)
	assert.Equal(t, fixture.clk.Now(), pr.WarmupStartedAt)

	// Resuming continues the warmup where it was.
	next[0].Status = model.EgressWarming
	require.NoError(t, fixture.w.Sync(ctx, next))
	assert.Equal(t, model.EgressWarming, fixture.ip(t, "192.0.2.10").Status)
	assert.Equal(t, before.WarmupStartedAt, fixture.ip(t, "192.0.2.10").WarmupStartedAt)

	// A warm IP declared warming stays active; one declared active is warm.
	next[1].Status = model.EgressWarming
	next[0].Status = model.EgressActive
	require.NoError(t, fixture.w.Sync(ctx, next))
	assert.Equal(t, model.EgressActive, fixture.ip(t, "192.0.2.20").Status)
	assert.Equal(t, model.EgressActive, fixture.ip(t, "192.0.2.10").Status)
	assert.Equal(t, 3, fixture.ip(t, "192.0.2.10").WarmupStage)

	// A paused warm IP resumed as warming is active again.
	next[0].Status = model.EgressPaused
	require.NoError(t, fixture.w.Sync(ctx, next))
	next[0].Status = model.EgressWarming
	require.NoError(t, fixture.w.Sync(ctx, next))
	assert.Equal(t, model.EgressActive, fixture.ip(t, "192.0.2.10").Status)
}

// flakyEgress fails chosen calls of an egress store.
type flakyEgress struct {
	ports.EgressStore
	mu         sync.Mutex
	failList   bool
	failPut    bool
	failDecide bool
}

func (e *flakyEgress) set(fn func(e *flakyEgress)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	fn(e)
}

func (e *flakyEgress) ListEgressIPs(ctx context.Context) ([]model.EgressIP, error) {
	e.mu.Lock()
	fail := e.failList
	e.mu.Unlock()
	if fail {
		return nil, model.ErrUnavailable
	}
	return e.EgressStore.ListEgressIPs(ctx)
}

func (e *flakyEgress) PutEgressIP(ctx context.Context, ip model.EgressIP) error {
	if e.failPut {
		return model.ErrUnavailable
	}
	return e.EgressStore.PutEgressIP(ctx, ip)
}

func (e *flakyEgress) DecideWarmup(ctx context.Context, d model.WarmupDecision) (bool, error) {
	if e.failDecide {
		return false, model.ErrUnavailable
	}
	return e.EgressStore.DecideWarmup(ctx, d)
}

func TestWarmupFailsClosedWithoutInventory(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	eg := &flakyEgress{EgressStore: f.db, failList: true}
	w, err := reputation.NewWarmup(eg, f.svc, model.DefaultWarmupSchedule())
	require.NoError(t, err)
	_, limited, err := w.DailyCap(t.Context(), model.PoolTx)
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.True(t, limited)
	require.ErrorIs(t, w.Sync(t.Context(), nil), model.ErrUnavailable)
	_, err = w.Decide(t.Context())
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestWarmupKeepsStaleSnapshot(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	eg := &flakyEgress{EgressStore: f.db}
	ips, schedule, err := reputation.ParseInventory(strings.NewReader(inventoryJSON))
	require.NoError(t, err)
	w, err := reputation.NewWarmup(eg, f.svc, schedule)
	require.NoError(t, err)
	require.NoError(t, w.Sync(t.Context(), ips))
	eg.set(func(e *flakyEgress) { e.failList = true })
	f.clk.Advance(2 * time.Minute)
	c, limited, err := w.DailyCap(t.Context(), model.PoolTx)
	require.NoError(t, err)
	assert.True(t, limited)
	assert.Equal(t, 20, c)
}

func TestWarmupWriteFailures(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ips, schedule, err := reputation.ParseInventory(strings.NewReader(inventoryJSON))
	require.NoError(t, err)
	eg := &flakyEgress{EgressStore: fixture.db, failPut: true}
	warmup, err := reputation.NewWarmup(eg, fixture.svc, schedule)
	require.NoError(t, err)
	require.ErrorIs(t, warmup.Sync(t.Context(), ips), model.ErrUnavailable)

	eg.failPut = false
	require.NoError(t, warmup.Sync(t.Context(), ips))
	eg.failPut = true
	require.ErrorIs(t, warmup.Sync(t.Context(), ips[:1]), model.ErrUnavailable, "retiring fails too")

	eg.failDecide = true
	fixture.clk.Advance(24 * time.Hour)
	n, err := warmup.Decide(t.Context())
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Zero(t, n)
}

func TestWarmupDecideCountsFailure(t *testing.T) {
	t.Parallel()
	f := newWarmup(t)
	w, err := reputation.NewWarmup(f.db, f.serviceOver(t, &flakyStore{ReputationStore: f.rep, failList: true}), f.w.Schedule())
	require.NoError(t, err)
	f.clk.Advance(24 * time.Hour)
	_, err = w.Decide(t.Context())
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestRunStopsWithContext(t *testing.T) {
	t.Parallel()
	f := newWarmup(t)
	dayOutcomes(t, f, bounces(1000, 0))
	f.observe(t, bounces(200, 10))
	f.clk.Advance(24 * time.Hour)
	ctx := stopAfterOnePass{t.Context()}
	require.NoError(t, reputation.Run(ctx, f.svc, f.w))
	assert.Equal(t, 1, f.ip(t, "192.0.2.10").WarmupStage, "one pass ran")
	assert.Equal(t, model.BreakerHalfOpen, f.breaker(t, orgSubj()).State)
	require.NoError(t, reputation.Run(ctx, f.serviceOver(t, &flakyStore{ReputationStore: f.rep, failGet: true}), nil))
}

// stopAfterOnePass is done from the start but reports no error, so Run
// makes exactly one pass with working store calls and then returns.
type stopAfterOnePass struct{ context.Context }

var closed = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

func (stopAfterOnePass) Done() <-chan struct{} { return closed }
