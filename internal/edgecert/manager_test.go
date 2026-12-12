package edgecert_test

import (
	"crypto/tls"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/edgecert"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

const host = "links.acme.example"

func TestNewRequiresItsDependencies(t *testing.T) {
	t.Parallel()
	_, err := edgecert.New(edgecert.Deps{})
	require.Error(t, err)
}

func TestAuthorizedAsksTheCoreAndRemembersTheAnswer(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore(host))
	assert.True(t, rig.manager.Authorized(t.Context(), host))
	assert.True(t, rig.manager.Authorized(t.Context(), "LINKS.acme.example:443"), "the name is normalized")
	assert.Equal(t, 1, rig.core.authorizeCalls, "one core call for both")

	rig.clock.Advance(edgecert.DefaultAllowTTL)
	assert.True(t, rig.manager.Authorized(t.Context(), host))
	assert.Equal(t, 2, rig.core.authorizeCalls, "an allowed answer is reused for five minutes")
}

func TestAuthorizedRefusesWhatTheCoreRefusesAndRechecksSoon(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore())
	assert.False(t, rig.manager.Authorized(t.Context(), host))
	assert.False(t, rig.manager.Authorized(t.Context(), host))
	assert.Equal(t, 1, rig.core.authorizeCalls)

	rig.core.set(func(f *fakeCore) { f.allowed[host] = true })
	rig.clock.Advance(edgecert.DefaultRefuseTTL)
	assert.True(t, rig.manager.Authorized(t.Context(), host), "a refusal is rechecked after a minute")
}

func TestAuthorizedNeverAsksAboutImplausibleNames(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore("*.acme.example"))
	for _, name := range []string{"", "localhost", "*.acme.example", "a b.example", "[::1]", "x/y.example", "a\x00b.example"} {
		assert.False(t, rig.manager.Authorized(t.Context(), name), "%q", name)
	}
	assert.False(t, rig.manager.Authorized(t.Context(), "a."+string(make([]byte, 300))))
	assert.Zero(t, rig.core.authorizeCalls)
}

func TestAuthorizedFailsClosedWhenTheCoreIsDown(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore(host))
	rig.core.set(func(f *fakeCore) { f.authErr = errBoom })
	assert.False(t, rig.manager.Authorized(t.Context(), host))
	rig.core.set(func(f *fakeCore) { f.authErr = nil })
	assert.True(t, rig.manager.Authorized(t.Context(), host), "an error is not cached")
}

func handshake(harness *rig, name string) (*tls.Certificate, error) {
	return harness.manager.GetCertificate(&tls.ClientHelloInfo{ServerName: name})
}

func TestOrderThenServeFromTheCache(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore(host))
	cert, err := handshake(rig, host)
	require.NoError(t, err)
	require.NotNil(t, cert)
	assert.Equal(t, 1, rig.issuer.count(), "ordered on demand")
	assert.Contains(t, rig.core.completed, host)

	again, err := handshake(rig, host)
	require.NoError(t, err)
	assert.Same(t, cert, again)
	assert.Equal(t, 1, rig.issuer.count())
}

func TestHandshakeForARefusedHostGetsNoCertificateAndNoOrder(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore())
	for _, name := range []string{host, "", "victim.example", "mta-sts.victim.example"} {
		_, err := handshake(rig, name)
		require.Error(t, err, name)
	}
	assert.Zero(t, rig.issuer.count(), "nothing is ordered for a host the core refuses")
}

func TestARemovedHostStopsBeingServed(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore(host))
	_, err := handshake(rig, host)
	require.NoError(t, err)

	rig.core.set(func(f *fakeCore) { f.allowed[host] = false })
	rig.clock.Advance(edgecert.DefaultAllowTTL)
	_, err = handshake(rig, host)
	require.Error(t, err, "the decision is rechecked and the cached certificate dropped")
}

func TestRefreshPicksUpARenewedCertificateAndSurvivesACoreOutage(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore(host))
	first, err := handshake(rig, host)
	require.NoError(t, err)

	renewed := selfSigned(host, epoch, 90*24*time.Hour)
	rig.core.set(func(f *fakeCore) { f.bundles[host] = renewed })
	rig.clock.Advance(edgecert.DefaultRefreshInterval)
	second, err := handshake(rig, host)
	require.NoError(t, err)
	assert.NotSame(t, first, second, "the renewed certificate is served after the refresh interval")

	rig.core.set(func(f *fakeCore) { f.getErr = errBoom })
	rig.clock.Advance(edgecert.DefaultRefreshInterval)
	third, err := handshake(rig, host)
	require.NoError(t, err)
	assert.Same(t, second, third, "an unreachable core keeps the certificate in memory until it expires")

	rig.clock.Advance(91 * 24 * time.Hour)
	rig.core.set(func(f *fakeCore) { f.allowed[host] = true })
	_, err = handshake(rig, host)
	require.Error(t, err, "an expired certificate is never served")
}

func TestHandshakeFailsWhenTheCoreHoldsUnparsableData(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore(host))
	rig.core.set(func(f *fakeCore) {
		f.bundles[host] = edgecert.Bundle{ChainPEM: "junk", KeyPEM: "junk", NotAfter: epoch.Add(time.Hour)}
	})
	_, err := handshake(rig, host)
	require.Error(t, err)
}

func TestOrderFailureIsReportedToTheCoreWithItsClass(t *testing.T) {
	t.Parallel()
	for name, class := range map[string]edgecert.FailureClass{
		"challenge": edgecert.FailureChallenge, "rate limited": edgecert.FailureACMERateLimited,
		"unavailable": edgecert.FailureACMEUnavailable,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig := newRig(t, newFakeCore(host))
			rig.issuer.err = &edgecert.IssueError{Class: class, Err: errBoom}
			require.Error(t, rig.manager.Order(t.Context(), host, "issue"))
			assert.Equal(t, []edgecert.FailureClass{class}, rig.core.failed)
			assert.Empty(t, rig.core.completed)
		})
	}
	t.Run("an error without a class counts as other", func(t *testing.T) {
		t.Parallel()
		rig := newRig(t, newFakeCore(host))
		rig.issuer.err = errBoom
		require.Error(t, rig.manager.Order(t.Context(), host, "renew"))
		assert.Equal(t, []edgecert.FailureClass{edgecert.FailureOther}, rig.core.failed)
	})
}

func TestOrderDoesNothingWithoutTheLease(t *testing.T) {
	t.Parallel()
	for _, outcome := range []edgecert.Outcome{
		edgecert.OutcomeLeaseHeld, edgecert.OutcomeBackoff, edgecert.OutcomeRateLimited, edgecert.OutcomeNotNeeded, edgecert.OutcomeNotAuthorized,
	} {
		rig := newRig(t, newFakeCore(host))
		rig.core.set(func(f *fakeCore) { f.outcome = outcome })
		require.NoError(t, rig.manager.Order(t.Context(), host, "issue"), outcome)
		assert.Zero(t, rig.issuer.count(), outcome)
	}
}

func TestOrderReportsCoreFailures(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore(host))
	rig.core.set(func(f *fakeCore) { f.beginErr = errBoom })
	require.ErrorIs(t, rig.manager.Order(t.Context(), host, "issue"), errBoom)

	rig.core.set(func(f *fakeCore) { f.beginErr = nil; f.completeE = errBoom })
	require.ErrorIs(t, rig.manager.Order(t.Context(), host, "issue"), errBoom)
}

func TestReconcileOrdersIssuesAndRenewalsAndCountsExpiring(t *testing.T) {
	t.Parallel()
	other := "mta-sts.acme.example"
	rig := newRig(t, newFakeCore(host, other))
	rig.core.set(func(f *fakeCore) {
		f.work = []edgecert.Work{
			{Host: host},
			{Host: other, NotAfter: epoch.Add(10 * 24 * time.Hour)},
		}
	})
	require.NoError(t, rig.manager.Reconcile(t.Context()))
	assert.Equal(t, []string{host, other}, rig.issuer.calls)
	assert.Len(t, rig.core.completed, 2)
}

func TestReconcileKeepsGoingAfterAFailedHost(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore(host, "mta-sts.acme.example"))
	rig.core.set(func(f *fakeCore) { f.work = []edgecert.Work{{Host: host}, {Host: "mta-sts.acme.example"}} })
	rig.issuer.err = errBoom
	require.Error(t, rig.manager.Reconcile(t.Context()))
	assert.Equal(t, 2, rig.issuer.count(), "every host is tried")

	rig.core.set(func(f *fakeCore) { f.workErr = errBoom })
	require.ErrorIs(t, rig.manager.Reconcile(t.Context()), errBoom)
}

func TestRenewalTimingFollowsTheCoresWindow(t *testing.T) {
	t.Parallel()
	// The core lists a host once its certificate is inside the renewal
	// window; the manager orders what it lists and nothing else.
	rig := newRig(t, newFakeCore(host))
	rig.issuer.life = 90 * 24 * time.Hour
	require.NoError(t, rig.manager.Order(t.Context(), host, "issue"))
	issued := rig.core.completed[host]

	rig.clock.Advance(59 * 24 * time.Hour)
	require.NoError(t, rig.manager.Reconcile(t.Context()))
	assert.Equal(t, 1, rig.issuer.count(), "nothing listed: nothing ordered")

	rig.clock.Advance(2 * 24 * time.Hour)
	rig.core.set(func(f *fakeCore) { f.work = []edgecert.Work{{Host: host, NotAfter: issued.NotAfter}} })
	require.NoError(t, rig.manager.Reconcile(t.Context()))
	assert.Equal(t, 2, rig.issuer.count(), "listed inside the window: renewed")
	assert.True(t, rig.core.completed[host].NotAfter.After(issued.NotAfter))
}

func TestRunReconcilesUntilItsContextEnds(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore(host))
	rig.core.set(func(f *fakeCore) { f.work = []edgecert.Work{{Host: host}} })
	runCtx, stop := contextWithCancel(t.Context())
	done := make(chan struct{})
	go func() { rig.manager.Run(runCtx); close(done) }()
	require.Eventually(t, func() bool { return rig.issuer.count() >= 1 }, 5*time.Second, 5*time.Millisecond)
	stop()
	<-done
}

func TestIssueErrorUnwraps(t *testing.T) {
	t.Parallel()
	err := &edgecert.IssueError{Class: edgecert.FailureChallenge, Err: errBoom}
	require.ErrorIs(t, err, errBoom)
	assert.Contains(t, err.Error(), "challenge_failed")
	assert.NotErrorIs(t, err, edgecert.ErrNoCertificate)
}

func TestHandshakeFailsWhenTheOnDemandOrderFails(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore(host))
	rig.issuer.err = &edgecert.IssueError{Class: edgecert.FailureChallenge, Err: errBoom}
	_, err := handshake(rig, host)
	require.Error(t, err)
	assert.Equal(t, []edgecert.FailureClass{edgecert.FailureChallenge}, rig.core.failed, "the core backs the host off")
}

func TestRunSurvivesAFailingPass(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore(host))
	rig.core.set(func(f *fakeCore) { f.workErr = errBoom })
	runCtx, stop := contextWithCancel(t.Context())
	done := make(chan struct{})
	go func() { rig.manager.Run(runCtx); close(done) }()
	stop()
	<-done
}

// failingMeter fails the nth instrument it is asked for.
type failingMeter struct {
	metric.Meter
	failAt, calls int
}

func (m *failingMeter) Int64Counter(name string, options ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	m.calls++
	if m.calls == m.failAt {
		return nil, errBoom
	}
	return m.Meter.Int64Counter(name, options...)
}

func (m *failingMeter) Int64ObservableGauge(name string, options ...metric.Int64ObservableGaugeOption) (metric.Int64ObservableGauge, error) {
	m.calls++
	if m.calls == m.failAt {
		return nil, errBoom
	}
	return m.Meter.Int64ObservableGauge(name, options...)
}

func TestNewReportsInstrumentFailures(t *testing.T) {
	t.Parallel()
	for failAt := 1; failAt <= 4; failAt++ {
		_, err := edgecert.New(edgecert.Deps{
			Core: newFakeCore(), Issuer: &fakeIssuer{}, Clock: clock.NewManual(epoch), Logger: slog.New(slog.DiscardHandler),
			Meter: &failingMeter{Meter: noop.NewMeterProvider().Meter("x"), failAt: failAt},
		})
		require.Error(t, err, failAt)
	}
}
