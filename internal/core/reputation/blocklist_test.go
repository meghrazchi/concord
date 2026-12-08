package reputation_test

import (
	"context"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/reputation"
)

// lists is a fake blocklist checker: listed IPs, failing IPs.
type lists struct {
	mu     sync.Mutex
	listed map[netip.Addr]bool
	failed map[netip.Addr]bool
	calls  int
}

func (l *lists) CheckBlocklists(_ context.Context, ips []netip.Addr) []ports.BlocklistResult {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	out := make([]ports.BlocklistResult, 0, len(ips))
	for _, ip := range ips {
		out = append(out, ports.BlocklistResult{IP: ip, List: "zen", Listed: l.listed[ip], Failed: l.failed[ip]})
	}
	return out
}

func (l *lists) set(listed, failed map[netip.Addr]bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.listed, l.failed = listed, failed
}

var (
	ipTx1  = netip.MustParseAddr("192.0.2.10")
	ipTx2  = netip.MustParseAddr("192.0.2.11")
	ipMkt  = netip.MustParseAddr("192.0.2.20")
	ipProb = netip.MustParseAddr("2001:db8::30")
)

type dogFixture struct {
	*warmFixture
	lists  *lists
	dog    *reputation.Watchdog
	reader *sdkmetric.ManualReader
}

func newDog(t *testing.T) *dogFixture {
	t.Helper()
	f := &dogFixture{warmFixture: newWarmup(t), lists: &lists{}, reader: sdkmetric.NewManualReader()}
	var err error
	f.dog, err = reputation.NewWatchdog(f.db, f.w, f.lists, f.clk, nil,
		sdkmetric.NewMeterProvider(sdkmetric.WithReader(f.reader)).Meter("test"), 0)
	require.NoError(t, err)
	return f
}

func (f *dogFixture) status(t *testing.T, ip netip.Addr) model.EgressStatus {
	t.Helper()
	ips, err := f.db.ListEgressIPs(t.Context())
	require.NoError(t, err)
	for i := range ips {
		if ips[i].IP == ip {
			return ips[i].Status
		}
	}
	t.Fatalf("no IP %s", ip)
	return ""
}

// metricNames returns the names of the collected metrics and their
// attribute keys.
func (f *dogFixture) metricKeys(t *testing.T) map[string][]string {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, f.reader.Collect(t.Context(), &rm))
	out := map[string][]string{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			var sets []string
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					for _, kv := range p.Attributes.ToSlice() {
						sets = append(sets, string(kv.Key))
					}
				}
			case metricdata.Gauge[int64]:
				for _, p := range d.DataPoints {
					for _, kv := range p.Attributes.ToSlice() {
						sets = append(sets, string(kv.Key))
					}
				}
			}
			out[m.Name] = sets
		}
	}
	return out
}

func TestWatchdogQuarantinesListedSendingIPs(t *testing.T) {
	t.Parallel()
	f := newDog(t)
	ctx := t.Context()
	f.lists.set(map[netip.Addr]bool{ipTx1: true, ipProb: true}, map[netip.Addr]bool{ipMkt: true})
	pass, err := f.dog.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 4, pass.Checked)
	assert.Len(t, pass.Listed, 2)
	assert.Len(t, pass.Failed, 1)
	assert.Equal(t, []netip.Addr{ipTx1}, pass.Quarantined, "a paused IP is listed but not sending")

	assert.Equal(t, model.EgressQuarantined, f.status(t, ipTx1))
	assert.Equal(t, model.EgressWarming, f.status(t, ipTx2))
	assert.Equal(t, model.EgressActive, f.status(t, ipMkt), "a failed lookup never quarantines")
	assert.Equal(t, model.EgressPaused, f.status(t, ipProb))
	c, limited := f.dailyCap(t, model.PoolTx)
	assert.True(t, limited)
	assert.Equal(t, 10, c, "the warmup no longer counts the quarantined IP")

	keys := f.metricKeys(t)
	assert.Contains(t, keys, "concord_ip_dnsbl_listed")
	assert.Contains(t, keys, "concord_dnsbl_checks_total")
	assert.Contains(t, keys, "concord_dnsbl_quarantines_total")
	for name, ks := range keys {
		for _, k := range ks {
			assert.NotContains(t, strings.ToLower(k), "org", "%s carries no organization label", name)
		}
	}

	// Idempotent: the next pass does not quarantine again.
	pass, err = f.dog.RunOnce(ctx)
	require.NoError(t, err)
	assert.Empty(t, pass.Quarantined)

	// A restart that declares the IP warming again keeps it quarantined.
	ips, _, err := reputation.ParseInventory(strings.NewReader(inventoryJSON))
	require.NoError(t, err)
	require.NoError(t, f.w.Sync(ctx, ips))
	assert.Equal(t, model.EgressQuarantined, f.status(t, ipTx1))
	// Declaring it paused takes it further out.
	for i := range ips {
		if ips[i].IP == ipTx1 {
			ips[i].Status = model.EgressPaused
		}
	}
	require.NoError(t, f.w.Sync(ctx, ips))
	assert.Equal(t, model.EgressPaused, f.status(t, ipTx1))
}

func TestWatchdogRelease(t *testing.T) {
	t.Parallel()
	f := newDog(t)
	ctx := t.Context()
	f.lists.set(map[netip.Addr]bool{ipTx1: true}, nil)
	_, err := f.dog.RunOnce(ctx)
	require.NoError(t, err)

	_, err = f.dog.Release(ctx, ipTx2)
	require.ErrorIs(t, err, model.ErrConflict, "not quarantined")
	_, err = f.dog.Release(ctx, netip.MustParseAddr("198.51.100.1"))
	require.ErrorIs(t, err, model.ErrNotFound)
	res, err := f.dog.Release(ctx, ipTx1)
	require.ErrorIs(t, err, model.ErrConflict, "still listed")
	require.Len(t, res, 1)
	f.lists.set(nil, map[netip.Addr]bool{ipTx1: true})
	_, err = f.dog.Release(ctx, ipTx1)
	require.ErrorIs(t, err, model.ErrConflict, "a failed lookup does not release")
	assert.Equal(t, model.EgressQuarantined, f.status(t, ipTx1))

	f.lists.set(nil, nil)
	f.clk.Advance(48 * time.Hour)
	_, err = f.dog.Release(ctx, netip.AddrFrom16(ipTx1.As16())) // v4-mapped form
	require.NoError(t, err)
	assert.Equal(t, model.EgressWarming, f.status(t, ipTx1))
	assert.Equal(t, model.Day(f.clk.Now()), f.ip(t, "192.0.2.10").StageDay)
}

// failingEgress fails every egress call.
type failingEgress struct{ ports.EgressStore }

func (failingEgress) ListEgressIPs(context.Context) ([]model.EgressIP, error) {
	return nil, model.ErrUnavailable
}

// readOnlyEgress lists but cannot write.
type readOnlyEgress struct{ ports.EgressStore }

func (readOnlyEgress) PutEgressIP(context.Context, model.EgressIP) error { return model.ErrUnavailable }

func TestWatchdogErrors(t *testing.T) {
	t.Parallel()
	f := newDog(t)
	ctx := t.Context()
	_, err := reputation.NewWatchdog(nil, nil, f.lists, f.clk, nil, nil, 0)
	require.Error(t, err)
	_, err = reputation.NewWatchdog(f.db, nil, f.lists, f.clk, nil, nil, time.Second)
	require.ErrorIs(t, err, model.ErrInvalid)

	broken, err := reputation.NewWatchdog(failingEgress{}, nil, f.lists, f.clk, nil, nil, time.Minute)
	require.NoError(t, err)
	_, err = broken.RunOnce(ctx)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = broken.Release(ctx, ipTx1)
	require.ErrorIs(t, err, model.ErrUnavailable)
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	require.NoError(t, broken.Run(cctx))

	f.lists.set(map[netip.Addr]bool{ipTx1: true}, nil)
	ro, err := reputation.NewWatchdog(readOnlyEgress{f.db}, nil, f.lists, f.clk, nil, nil, time.Minute)
	require.NoError(t, err)
	_, err = ro.RunOnce(ctx)
	require.ErrorIs(t, err, model.ErrUnavailable)

	// Nothing to check: no lookups.
	empty, err := reputation.NewWatchdog(emptyEgress{}, nil, f.lists, f.clk, nil, nil, time.Minute)
	require.NoError(t, err)
	before := f.lists.calls
	pass, err := empty.RunOnce(ctx)
	require.NoError(t, err)
	assert.Zero(t, pass.Checked)
	assert.Equal(t, before, f.lists.calls)
}

type emptyEgress struct{ ports.EgressStore }

func (emptyEgress) ListEgressIPs(context.Context) ([]model.EgressIP, error) { return nil, nil }

func TestWatchdogRunStopsWithContext(t *testing.T) {
	t.Parallel()
	f := newDog(t)
	f.lists.set(nil, map[netip.Addr]bool{ipTx1: true})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, f.dog.Run(ctx))
}

func TestWarnIsStickyUntilExpiry(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	subj := model.DomainSubject(orgID, domID, tx)
	until := f.clk.Now().Add(72 * time.Hour)

	require.ErrorIs(t, f.svc.Warn(ctx, model.ReputationSubject{}, model.CauseDMARCFailures, until), model.ErrInvalid)
	require.NoError(t, f.svc.Warn(ctx, subj, model.CauseDMARCFailures, f.clk.Now()), "an expired warning is ignored")
	assert.Equal(t, model.BreakerClosed, f.breaker(t, subj).State)

	require.NoError(t, f.svc.Warn(ctx, subj, model.CauseDMARCFailures, until))
	b := f.breaker(t, subj)
	assert.Equal(t, model.BreakerWarning, b.State)
	assert.Equal(t, model.CauseDMARCFailures, b.Cause)
	assert.Equal(t, until, b.CooldownUntil)
	assert.False(t, b.Paused(f.clk.Now()), "a warning never pauses")

	// A later warning extends; an earlier one does not shorten.
	require.NoError(t, f.svc.Warn(ctx, subj, model.CauseDMARCFailures, until.Add(time.Hour)))
	require.NoError(t, f.svc.Warn(ctx, subj, model.CauseDMARCFailures, until.Add(-time.Hour)))
	assert.Equal(t, until.Add(time.Hour), f.breaker(t, subj).CooldownUntil)

	// Clean delivery outcomes do not clear it before it expires.
	f.clk.Advance(10 * time.Minute)
	f.observe(t, bounces(1000, 0))
	assert.Equal(t, model.BreakerWarning, f.breaker(t, subj).State)

	f.clk.Advance(73 * time.Hour)
	f.observe(t, bounces(1000, 0))
	assert.Equal(t, model.BreakerClosed, f.breaker(t, subj).State)
}

func TestWarnLeavesOtherStates(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	subj := model.DomainSubject(orgID, domID, tx)
	f.observe(t, bounces(200, 6)) // a bounce warning
	require.Equal(t, model.BreakerWarning, f.breaker(t, subj).State)
	require.NoError(t, f.svc.Warn(ctx, subj, model.CauseDMARCFailures, f.clk.Now().Add(time.Hour)))
	assert.NotEqual(t, model.CauseDMARCFailures, f.breaker(t, subj).Cause)

	f.observe(t, bounces(200, 100)) // open
	require.Equal(t, model.BreakerOpen, f.breaker(t, subj).State)
	require.NoError(t, f.svc.Warn(ctx, subj, model.CauseDMARCFailures, f.clk.Now().Add(time.Hour)))
	assert.Equal(t, model.BreakerOpen, f.breaker(t, subj).State, "a warning never changes an open breaker")
}
