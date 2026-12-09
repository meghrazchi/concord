package porttest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// RateLimiterFactory returns a fresh limiter that reads time from clk.
type RateLimiterFactory func(t *testing.T, clk ports.Clock) ports.RateLimiter

// RunRateLimiterSuite checks ports.RateLimiter.
func RunRateLimiterSuite(t *testing.T, newLimiter RateLimiterFactory) {
	t.Helper()
	limit := ports.RateLimit{Limit: 5, Window: time.Minute}

	t.Run("fixed window, remaining and retry-after", func(t *testing.T) {
		clk := clock.NewManual(base)
		limiter := newLimiter(t, clk)
		ctx := t.Context()

		decision, err := limiter.Allow(ctx, "org:a:tx", limit, 2)
		require.NoError(t, err)
		assert.True(t, decision.Allowed)
		assert.Equal(t, 3, decision.Remaining)
		assert.Zero(t, decision.RetryAfter)
		sameTime(t, base.Add(time.Minute), decision.ResetAt, "the first grant opens the window")

		clk.Advance(20 * time.Second)
		decision, err = limiter.Allow(ctx, "org:a:tx", limit, 3)
		require.NoError(t, err)
		assert.True(t, decision.Allowed)
		assert.Equal(t, 0, decision.Remaining)
		sameTime(t, base.Add(time.Minute), decision.ResetAt, "the window does not slide")

		clk.Advance(10 * time.Second)
		decision, err = limiter.Allow(ctx, "org:a:tx", limit, 1)
		require.NoError(t, err)
		assert.False(t, decision.Allowed)
		assert.Equal(t, 0, decision.Remaining)
		assert.Equal(t, 30*time.Second, decision.RetryAfter)
		sameTime(t, base.Add(time.Minute), decision.ResetAt)

		clk.Set(base.Add(time.Minute))
		decision, err = limiter.Allow(ctx, "org:a:tx", limit, 5)
		require.NoError(t, err)
		assert.True(t, decision.Allowed, "a new window opens at ResetAt")
		assert.Equal(t, 0, decision.Remaining)
		sameTime(t, base.Add(2*time.Minute), decision.ResetAt)
	})

	t.Run("a denied call consumes nothing", func(t *testing.T) {
		clk := clock.NewManual(base)
		l := newLimiter(t, clk)
		ctx := t.Context()
		d, err := l.Allow(ctx, "k", limit, 4)
		require.NoError(t, err)
		require.True(t, d.Allowed)
		d, err = l.Allow(ctx, "k", limit, 2)
		require.NoError(t, err)
		assert.False(t, d.Allowed, "all or nothing")
		assert.Equal(t, 1, d.Remaining)
		d, err = l.Allow(ctx, "k", limit, 1)
		require.NoError(t, err)
		assert.True(t, d.Allowed, "the denied units were not consumed")
		assert.Equal(t, 0, d.Remaining)
	})

	t.Run("keys are independent", func(t *testing.T) {
		clk := clock.NewManual(base)
		l := newLimiter(t, clk)
		ctx := t.Context()
		d, err := l.Allow(ctx, "org:a:tx", limit, 5)
		require.NoError(t, err)
		require.True(t, d.Allowed)
		d, err = l.Allow(ctx, "org:b:tx", limit, 5)
		require.NoError(t, err)
		assert.True(t, d.Allowed)
		assert.Equal(t, 0, d.Remaining)
	})

	t.Run("concurrent calls never exceed the limit", func(t *testing.T) {
		clk := clock.NewManual(base)
		l := newLimiter(t, clk)
		ctx := t.Context()
		big := ports.RateLimit{Limit: 10, Window: time.Hour}
		type result struct {
			d   ports.RateDecision
			err error
		}
		results := race(raceCount, func(int) result {
			d, err := l.Allow(ctx, "shared", big, 1)
			return result{d, err}
		})
		granted := 0
		for _, r := range results {
			require.NoError(t, r.err)
			if r.d.Allowed {
				granted++
			}
		}
		assert.Equal(t, big.Limit, granted)
	})

	t.Run("invalid input", func(t *testing.T) {
		limiter := newLimiter(t, clock.NewManual(base))
		ctx := t.Context()
		for name, call := range map[string]func() error{
			"empty key":   func() error { _, err := limiter.Allow(ctx, "", limit, 1); return wrap("allow", err) },
			"zero units":  func() error { _, err := limiter.Allow(ctx, "k", limit, 0); return wrap("allow", err) },
			"above limit": func() error { _, err := limiter.Allow(ctx, "k", limit, limit.Limit+1); return wrap("allow", err) },
			"zero limit": func() error {
				_, err := limiter.Allow(ctx, "k", ports.RateLimit{Window: time.Minute}, 1)
				return wrap("allow", err)
			},
			"zero window": func() error {
				_, err := limiter.Allow(ctx, "k", ports.RateLimit{Limit: 1}, 1)
				return wrap("allow", err)
			},
			"negative unit": func() error { _, err := limiter.Allow(ctx, "k", limit, -1); return wrap("allow", err) },
		} {
			require.ErrorIs(t, call(), model.ErrInvalid, name)
		}
	})
}
