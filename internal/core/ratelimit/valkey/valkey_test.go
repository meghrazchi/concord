package valkey_test

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vk "github.com/valkey-io/valkey-go"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/core/ratelimit/valkey"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var base = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func newMiniLimiter(t *testing.T, addr string, clk ports.Clock) *valkey.Limiter {
	t.Helper()
	l, err := valkey.New(valkey.Config{URL: "valkey://" + addr, Timeout: 5 * time.Second}, clk)
	require.NoError(t, err)
	t.Cleanup(l.Close)
	return l
}

func TestContractMiniredis(t *testing.T) {
	t.Parallel()
	porttest.RunRateLimiterSuite(t, func(t *testing.T, clk ports.Clock) ports.RateLimiter {
		t.Helper()
		return newMiniLimiter(t, miniredis.RunT(t).Addr(), clk)
	})
}

func TestAllowMapsTheDecision(t *testing.T) {
	t.Parallel()
	m := miniredis.RunT(t)
	l := newMiniLimiter(t, m.Addr(), clock.NewManual(base))
	limit := ports.RateLimit{Limit: 2, Window: time.Minute}
	d, err := l.Allow(t.Context(), "org:a", limit, 2)
	require.NoError(t, err)
	assert.Equal(t, ports.RateDecision{Allowed: true, Remaining: 0, ResetAt: base.Add(time.Minute)}, d)
	d, err = l.Allow(t.Context(), "org:a", limit, 1)
	require.NoError(t, err)
	assert.False(t, d.Allowed)
	assert.Equal(t, time.Minute, d.RetryAfter)
	assert.Equal(t, []string{valkey.DefaultPrefix + "org:a"}, m.Keys())
}

func TestErrorsAreModelErrors(t *testing.T) {
	t.Parallel()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	limiter := newMiniLimiter(t, addr, clock.NewManual(base))

	_, err = limiter.Allow(t.Context(), "k", ports.RateLimit{Limit: 1, Window: time.Second}, 1)
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Contains(t, err.Error(), "ratelimit valkey: unavailable")
	assert.NotContains(t, err.Error(), addr)
	require.ErrorIs(t, limiter.Ping(t.Context()), model.ErrUnavailable)
	require.ErrorIs(t, limiter.Run(t.Context(), func(context.Context, vk.Client) error { return nil }), model.ErrUnavailable)

	_, err = limiter.Allow(t.Context(), "k", ports.RateLimit{Limit: 1, Window: time.Second}, 2)
	require.ErrorIs(t, err, model.ErrInvalid)
	var ve *model.ValidationError
	require.ErrorAs(t, err, &ve)
	assert.Equal(t, "rate_limit", ve.Field)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = limiter.Allow(ctx, "k", ports.RateLimit{Limit: 1, Window: time.Second}, 1)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, model.ErrUnavailable)
}

func TestRunSharesTheClient(t *testing.T) {
	t.Parallel()
	m := miniredis.RunT(t)
	l := newMiniLimiter(t, m.Addr(), clock.NewManual(base))
	require.NoError(t, l.Run(t.Context(), func(ctx context.Context, c vk.Client) error {
		return c.Do(ctx, c.B().Set().Key("x").Value("1").Build()).Error()
	}))
	got, err := m.Get("x")
	require.NoError(t, err)
	assert.Equal(t, "1", got)
	boom := errors.New("boom")
	err = l.Run(t.Context(), func(context.Context, vk.Client) error { return boom })
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestConfigurationErrors(t *testing.T) {
	t.Parallel()
	_, err := valkey.ParseURL("valkey://:pw@h/x")
	require.ErrorIs(t, err, model.ErrInvalid)
	assert.NotContains(t, err.Error(), "pw")
	sec, err := valkey.ParseURL("valkeys://:pw@h")
	require.NoError(t, err)
	assert.Equal(t, valkey.Security{TLS: true, Auth: true}, sec)

	_, err = valkey.New(valkey.Config{URL: "nope://"}, clock.Real{})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = valkey.New(valkey.Config{URL: "valkey://h", PoolSize: valkey.MaxPoolSize + 1}, clock.Real{})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = valkey.New(valkey.Config{URL: "valkey://h"}, nil)
	require.Error(t, err)
}
