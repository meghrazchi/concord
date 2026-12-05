package memory_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunRateLimiterSuite(t, func(_ *testing.T, clk ports.Clock) ports.RateLimiter { return memory.New(clk) })
}

func TestCanceledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := memory.New(clock.Real{}).Allow(ctx, "k", ports.RateLimit{Limit: 1, Window: time.Second}, 1)
	require.ErrorIs(t, err, context.Canceled)
}

func TestEndedWindowsAreSwept(t *testing.T) {
	t.Parallel()
	clk := clock.NewManual(time.Unix(0, 0))
	l := memory.New(clk)
	limit := ports.RateLimit{Limit: 1, Window: time.Second}
	for i := range 2048 {
		clk.Advance(time.Second)
		d, err := l.Allow(t.Context(), "k"+string(rune('a'+i%26)), limit, 1)
		require.NoError(t, err)
		assert.True(t, d.Allowed, "each window has ended before the next call")
	}
}
