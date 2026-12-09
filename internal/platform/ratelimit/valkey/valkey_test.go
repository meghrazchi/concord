package valkey

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vk "github.com/valkey-io/valkey-go"

	"github.com/meghrazchi/concord/internal/platform/clock"
)

var base = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func newLimiter(t *testing.T, addr string, clk clock.Clock, mod ...func(*Config)) *Limiter {
	t.Helper()
	// A generous timeout keeps loaded CI runners (-race, stress runs) from
	// failing calls. A test that needs a short bound sets it (l.cfg.Timeout)
	// only for the call that must time out, never for calls that must pass.
	cfg := Config{URL: "valkey://" + addr, Timeout: 5 * time.Second}
	for _, m := range mod {
		m(&cfg)
	}
	limiter, err := New(cfg, clk)
	require.NoError(t, err)
	t.Cleanup(limiter.Close)
	return limiter
}

func TestKeysAreNamespacedAndExpireAtReset(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	clk := clock.NewManual(base)
	limiter := newLimiter(t, server.Addr(), clk)
	limit := Limit{Limit: 3, Window: time.Minute}

	_, err := limiter.Allow(t.Context(), "org:a:send:hour", limit, 1)
	require.NoError(t, err)
	assert.Equal(t, []string{"rl:org:a:send:hour"}, server.Keys())
	assert.Equal(t, time.Minute, server.TTL("rl:org:a:send:hour"))

	clk.Advance(20 * time.Second)
	_, err = limiter.Allow(t.Context(), "org:a:send:hour", limit, 1)
	require.NoError(t, err)
	assert.Equal(t, 40*time.Second, server.TTL("rl:org:a:send:hour"), "the TTL always ends at the reset")

	decision, err := limiter.Allow(t.Context(), "org:a:send:hour", limit, 2)
	require.NoError(t, err)
	require.False(t, decision.Allowed)
	assert.Equal(t, 40*time.Second, server.TTL("rl:org:a:send:hour"), "a denied call writes nothing")

	server.FastForward(40 * time.Second)
	assert.False(t, server.Exists("rl:org:a:send:hour"), "an ended window disappears")
	clk.Advance(40 * time.Second)
	decision, err = limiter.Allow(t.Context(), "org:a:send:hour", limit, 3)
	require.NoError(t, err)
	assert.True(t, decision.Allowed)
	assert.Equal(t, 0, decision.Remaining)
	assert.True(t, base.Add(2*time.Minute).Equal(decision.ResetAt))
}

func TestCustomPrefixAndSubMillisecondWindow(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	limiter := newLimiter(t, server.Addr(), clock.NewManual(base), func(c *Config) { c.Prefix = "test:" })
	d, err := limiter.Allow(t.Context(), "k", Limit{Limit: 1, Window: time.Microsecond}, 1)
	require.NoError(t, err)
	assert.True(t, d.Allowed)
	assert.True(t, base.Add(time.Millisecond).Equal(d.ResetAt), "windows round up to 1ms")
	assert.True(t, server.Exists("test:k"))
}

func TestScriptReloadsAfterFlush(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	limiter := newLimiter(t, server.Addr(), clock.NewManual(base))
	limit := Limit{Limit: 5, Window: time.Minute}
	_, err := limiter.Allow(t.Context(), "k", limit, 1)
	require.NoError(t, err)
	c := *limiter.client.Load()
	require.NoError(t, c.Do(t.Context(), c.B().ScriptFlush().Build()).Error())
	d, err := limiter.Allow(t.Context(), "k", limit, 1)
	require.NoError(t, err, "NOSCRIPT falls back to EVAL")
	assert.Equal(t, 3, d.Remaining)
}

func TestConcurrentCallersNeverExceedTheLimit(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	limiter := newLimiter(t, server.Addr(), clock.Real{})
	limit := Limit{Limit: 100, Window: time.Hour}
	var granted, failed atomic.Int64
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Go(func() {
			n := 1 + i%3
			d, err := limiter.Allow(context.Background(), "shared", limit, n)
			if err != nil {
				failed.Add(1)
			} else if d.Allowed {
				granted.Add(int64(n))
			}
		})
	}
	wg.Wait()
	require.Zero(t, failed.Load())
	assert.LessOrEqual(t, granted.Load(), int64(limit.Limit))
	assert.Equal(t, "100", server.HGet("rl:shared", "u"), "the units stored are the units granted")
	assert.Equal(t, int64(100), granted.Load())
}

func TestInvalidInputAndCanceledContext(t *testing.T) {
	t.Parallel()
	limiter := newLimiter(t, "127.0.0.1:1", clock.NewManual(base))
	_, err := limiter.Allow(t.Context(), "k", Limit{Limit: 1, Window: time.Second}, 2)
	require.ErrorIs(t, err, ErrInvalid)

	far := newLimiter(t, "127.0.0.1:1", clock.NewManual(time.Unix(0, 0).Add(-time.Hour)))
	_, err = far.Allow(t.Context(), "k", Limit{Limit: 1, Window: time.Second}, 1)
	require.ErrorIs(t, err, ErrInvalid, "times before 1970 are refused")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = limiter.Allow(ctx, "k", Limit{Limit: 1, Window: time.Second}, 1)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrUnavailable)
}

func TestServerDownIsUnavailableAndConnectsLazily(t *testing.T) {
	t.Parallel()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	limiter := newLimiter(t, addr, clock.NewManual(base))
	start := time.Now()
	_, err = limiter.Allow(t.Context(), "k", Limit{Limit: 1, Window: time.Second}, 1)
	require.ErrorIs(t, err, ErrUnavailable)
	assert.NotContains(t, err.Error(), addr, "errors do not echo the server")
	require.ErrorIs(t, limiter.Ping(t.Context()), ErrUnavailable)
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestServerErrorIsUnavailable(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	limiter := newLimiter(t, server.Addr(), clock.NewManual(base))
	require.NoError(t, limiter.Ping(t.Context()))
	server.SetError("LOADING org:secret is loading")
	_, err := limiter.Allow(t.Context(), "org:secret", Limit{Limit: 1, Window: time.Second}, 1)
	require.ErrorIs(t, err, ErrUnavailable)
	assert.NotContains(t, err.Error(), "secret", "server replies are not echoed")
}

// stallProxy forwards TCP to target until stalled; then it stops relaying
// replies, like a server that hangs.
type stallProxy struct {
	ln      net.Listener
	target  string
	stalled atomic.Bool
}

func newStallProxy(t *testing.T, target string) *stallProxy {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &stallProxy{ln: ln, target: target}
	t.Cleanup(func() { _ = ln.Close() })
	go p.serve()
	return p
}

func (p *stallProxy) serve() {
	for {
		in, err := p.ln.Accept()
		if err != nil {
			return
		}
		out, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", p.target)
		if err != nil {
			_ = in.Close()
			continue
		}
		go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := out.Read(buf)
				if err != nil {
					_ = in.Close()
					return
				}
				if p.stalled.Load() {
					continue // drop replies
				}
				if _, err := in.Write(buf[:n]); err != nil {
					return
				}
			}
		}()
	}
}

func TestHungServerTimesOutQuickly(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	p := newStallProxy(t, server.Addr())
	limiter := newLimiter(t, p.ln.Addr().String(), clock.NewManual(base))
	// Warm up (connect, load the script) under newLimiter's generous
	// timeout: on a loaded runner those round trips can exceed 50ms. Only
	// the call that must time out runs under the short bound.
	require.NoError(t, limiter.Ping(t.Context()))
	limiter.cfg.Timeout = 50 * time.Millisecond
	p.stalled.Store(true)
	start := time.Now()
	_, err := limiter.Allow(t.Context(), "k", Limit{Limit: 1, Window: time.Second}, 1)
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Contains(t, err.Error(), "timeout")
	assert.Less(t, time.Since(start), time.Second, "the per-call timeout bounds the wait")
}

func TestBreakerOpensAndRecovers(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	clk := clock.NewManual(base)
	limiter := newLimiter(t, server.Addr(), clk, func(c *Config) {
		c.BreakerThreshold = 2
		c.BreakerCooldown = 10 * time.Second
	})
	limit := Limit{Limit: 5, Window: time.Minute}
	require.NoError(t, limiter.Ping(t.Context()))

	server.SetError("ERR down")
	for range 2 {
		_, err := limiter.Allow(t.Context(), "k", limit, 1)
		require.ErrorIs(t, err, ErrUnavailable)
		require.NotErrorIs(t, err, errBreakerOpen)
	}
	server.SetError("")
	_, err := limiter.Allow(t.Context(), "k", limit, 1)
	require.ErrorIs(t, err, ErrUnavailable)
	require.ErrorIs(t, err, errBreakerOpen, "the open breaker fails at once, even if the server is back")

	clk.Advance(10 * time.Second)
	server.SetError("ERR still down")
	_, err = limiter.Allow(t.Context(), "k", limit, 1)
	require.NotErrorIs(t, err, errBreakerOpen, "after the cooldown one call probes")
	require.ErrorIs(t, err, ErrUnavailable)
	_, err = limiter.Allow(t.Context(), "k", limit, 1)
	require.ErrorIs(t, err, errBreakerOpen, "a failed probe reopens the breaker")

	clk.Advance(10 * time.Second)
	server.SetError("")
	d, err := limiter.Allow(t.Context(), "k", limit, 1)
	require.NoError(t, err, "a successful probe closes the breaker")
	assert.True(t, d.Allowed)
	_, err = limiter.Allow(t.Context(), "k", limit, 1)
	require.NoError(t, err)
}

func TestBreakerAdmitsOneProbeAtATime(t *testing.T) {
	t.Parallel()
	clk := clock.NewManual(base)
	limiter := newLimiter(t, "127.0.0.1:1", clk, func(c *Config) { c.BreakerThreshold = 1 })
	limiter.failures.Store(1)
	probe, err := limiter.admit()
	require.NoError(t, err)
	require.True(t, probe)
	_, err = limiter.admit()
	require.ErrorIs(t, err, errBreakerOpen, "a second caller does not probe concurrently")
}

func TestConcurrentCallersShareOneConnect(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	limiter := newLimiter(t, server.Addr(), clock.NewManual(base))
	release := make(chan struct{})
	var dials atomic.Int64
	limiter.dial = func(opt vk.ClientOption) (vk.Client, error) {
		dials.Add(1)
		<-release
		return vk.NewClient(opt)
	}
	errs := make(chan error, 8)
	for range 8 {
		go func() { errs <- limiter.Ping(context.Background()) }()
	}
	require.Eventually(t, func() bool { return dials.Load() == 1 }, time.Second, time.Millisecond)
	close(release)
	for range 8 {
		require.NoError(t, <-errs)
	}
	assert.Equal(t, int64(1), dials.Load())
}

func TestConnectFailureIsRetried(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	limiter := newLimiter(t, server.Addr(), clock.NewManual(base))
	dialReal := limiter.dial
	fail := true
	limiter.dial = func(opt vk.ClientOption) (vk.Client, error) {
		if fail {
			return nil, errors.New("refused")
		}
		return dialReal(opt)
	}
	err := limiter.Ping(t.Context())
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Contains(t, err.Error(), "connection error")
	fail = false
	require.NoError(t, limiter.Ping(t.Context()), "the next call connects again")
}

func TestSlowConnectIsBoundedByTheCallTimeout(t *testing.T) {
	t.Parallel()
	limiter := newLimiter(t, "127.0.0.1:1", clock.NewManual(base), func(c *Config) { c.Timeout = 20 * time.Millisecond })
	release := make(chan struct{})
	limiter.dial = func(vk.ClientOption) (vk.Client, error) {
		<-release
		return nil, errors.New("refused")
	}
	t.Cleanup(func() { close(release) })
	err := limiter.Ping(t.Context())
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Contains(t, err.Error(), "timeout")
}

func TestClosed(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	limiter := newLimiter(t, server.Addr(), clock.NewManual(base))
	require.NoError(t, limiter.Ping(t.Context()))
	limiter.Close()
	err := limiter.Ping(t.Context())
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Contains(t, err.Error(), "closed")

	// A connect that finishes after Close is discarded.
	lateLimiter := newLimiter(t, server.Addr(), clock.NewManual(base))
	release := make(chan struct{})
	dialReal := lateLimiter.dial
	lateLimiter.dial = func(opt vk.ClientOption) (vk.Client, error) {
		<-release
		return dialReal(opt)
	}
	done := make(chan error)
	go func() { done <- lateLimiter.Ping(context.Background()) }()
	require.Eventually(t, func() bool { lateLimiter.mu.Lock(); defer lateLimiter.mu.Unlock(); return lateLimiter.pending != nil }, time.Second, time.Millisecond)
	lateLimiter.Close()
	close(release)
	require.ErrorIs(t, <-done, ErrUnavailable)
	assert.Nil(t, lateLimiter.client.Load())
}

func TestTLSAndAuth(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	server.RequireUserAuth("concord", "s3cret")
	limiter := newLimiter(t, server.Addr(), clock.NewManual(base), func(c *Config) { c.URL = "valkey://concord:s3cret@" + server.Addr() })
	require.NoError(t, limiter.Ping(t.Context()))
	bad := newLimiter(t, server.Addr(), clock.NewManual(base), func(c *Config) { c.URL = "valkey://concord:wrong@" + server.Addr() })
	err := bad.Ping(t.Context())
	require.ErrorIs(t, err, ErrUnavailable)
	assert.NotContains(t, err.Error(), "wrong")
}

func TestParseURL(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]Security{
		"valkey://localhost:6379":                   {},
		"redis://:pw@localhost:6379/2":              {Auth: true},
		"valkeys://user:pw@valkey.internal:6380":    {TLS: true, Auth: true},
		"rediss://valkey.internal?skip_verify=true": {TLS: true, SkipVerify: true},
		"valkeys://:pw@valkey.internal?db=3":        {TLS: true, Auth: true},
	} {
		got, err := ParseURL(raw)
		require.NoError(t, err, raw)
		assert.Equal(t, want, got, raw)
	}
	for _, raw := range []string{"", "http://x", "unix:///tmp/valkey.sock", "valkey://h/a/b", "valkey://:pw@h/x"} {
		_, err := ParseURL(raw)
		require.ErrorIs(t, err, ErrInvalid, raw)
		if strings.Contains(raw, "pw") {
			assert.NotContains(t, err.Error(), "pw")
		}
	}
}

// Regression: valkey-go turns master_set into a Sentinel client whose
// sentinel connections get no TLS and no password, while Security still
// reported TLS and Auth, so the prod rules passed. Every query parameter but
// db and skip_verify is refused, without echoing the URL.
func TestParseURLRefusesUnsupportedQueryParameters(t *testing.T) {
	t.Parallel()
	for _, q := range []string{
		"master_set=mymaster", "addr=other.internal:6379", "dial_timeout=1h", "write_timeout=0s",
		"protocol=2", "client_cache=1", "max_retries=3", "client_name=x", "db=1&master_set=mymaster", "unknown=1",
	} {
		raw := "valkeys://:s3cret@sentinel.internal:26379/0?" + q
		_, err := ParseURL(raw)
		require.ErrorIs(t, err, ErrInvalid, q)
		assert.NotContains(t, err.Error(), "s3cret", q)
		assert.NotContains(t, err.Error(), "sentinel.internal", q)
		_, err = New(Config{URL: raw}, clock.Real{})
		require.ErrorIs(t, err, ErrInvalid, q)
	}
	opt, err := Config{URL: "valkeys://:pw@h?db=2"}.withDefaults().clientOption()
	require.NoError(t, err)
	assert.Empty(t, opt.Sentinel.MasterSet)
	assert.Equal(t, []string{"h:6379"}, opt.InitAddress)
	assert.Equal(t, 2, opt.SelectDB)
	assert.True(t, opt.ForceSingleClient)
}

// Regression: PING answered while the script's writes failed (OOM under
// noeviction), so the health check stayed green while every send was
// refused. Ping now runs the script itself.
func TestPingExercisesTheWritePath(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	limiter := newLimiter(t, server.Addr(), clock.NewManual(base))
	require.NoError(t, limiter.Ping(t.Context()))
	assert.Equal(t, []string{"rl:" + HealthKey}, server.Keys())
	assert.Equal(t, time.Second, server.TTL("rl:"+HealthKey), "the health window expires")

	// A key of the wrong type makes the script fail where PING would not.
	server.Del("rl:" + HealthKey)
	require.NoError(t, server.Set("rl:"+HealthKey, "x"))
	err := limiter.Ping(t.Context())
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Contains(t, err.Error(), "server error")
}

// Regression: Ping shared the breaker's counter, so a passing readiness
// check reset the failures that sends were seeing.
func TestPingNeitherFeedsNorClearsTheBreaker(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	clk := clock.NewManual(base)
	limiter := newLimiter(t, server.Addr(), clk, func(c *Config) { c.BreakerThreshold = 3 })

	limiter.failures.Store(2)
	require.NoError(t, limiter.Ping(t.Context()))
	assert.Equal(t, int64(2), limiter.failures.Load(), "a passing Ping does not clear Allow's failures")

	server.SetError("ERR down")
	require.ErrorIs(t, limiter.Ping(t.Context()), ErrUnavailable)
	assert.Equal(t, int64(2), limiter.failures.Load(), "a failing Ping does not open the breaker")

	server.SetError("")
	limiter.failures.Store(3)
	limiter.openUntil.Store(clk.Now().Add(time.Hour).UnixNano())
	require.NoError(t, limiter.Ping(t.Context()), "Ping reports the server, not the breaker")
	_, err := limiter.Allow(t.Context(), "k", Limit{Limit: 1, Window: time.Second}, 1)
	require.ErrorIs(t, err, errBreakerOpen)
}

func TestPingClockOutOfRange(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	limiter := newLimiter(t, server.Addr(), clock.NewManual(time.UnixMilli(maxMillis)))
	err := limiter.Ping(t.Context())
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Contains(t, err.Error(), "clock out of range")
}

func TestConfigValidate(t *testing.T) {
	t.Parallel()
	ok := Config{URL: "valkey://h:6379"}
	require.NoError(t, ok.Validate())
	for name, c := range map[string]Config{
		"pool":      {URL: ok.URL, PoolSize: MaxPoolSize + 1},
		"negative":  {URL: ok.URL, Timeout: -1},
		"threshold": {URL: ok.URL, BreakerThreshold: -1},
		"url":       {URL: "nope://"},
	} {
		require.ErrorIs(t, c.Validate(), ErrInvalid, name)
		_, err := New(c, clock.Real{})
		require.Error(t, err, name)
	}
	_, err := New(ok, nil)
	require.Error(t, err)

	opt, err := Config{URL: "valkeys://h", PoolSize: 5}.withDefaults().clientOption()
	require.NoError(t, err)
	assert.Equal(t, 3, opt.PipelineMultiplex, "5 connections round up to 8")
	assert.True(t, opt.DisableCache)
	assert.True(t, opt.DisableRetry)
	assert.NotNil(t, opt.TLSConfig)
}

func TestProdIssues(t *testing.T) {
	t.Parallel()
	assert.Empty(t, Security{TLS: true, Auth: true}.ProdIssues())
	assert.Len(t, Security{}.ProdIssues(), 2)
	issues := Security{TLS: true, Auth: true, SkipVerify: true}.ProdIssues()
	require.Len(t, issues, 1)
	assert.Contains(t, issues[0], "skip_verify")
}

func TestInvalidErrorNamesTheField(t *testing.T) {
	t.Parallel()
	_, err := ParseURL("http://x")
	var ie *InvalidError
	require.ErrorAs(t, err, &ie)
	assert.Equal(t, "valkey_url", ie.Field)
	assert.Equal(t, "valkey_url: "+ie.Reason, err.Error())
}
