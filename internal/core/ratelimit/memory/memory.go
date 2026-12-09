// Package memory is the in-memory driver of ports.RateLimiter. Counters live
// in the process, so limits are per instance: use it for tests and local
// development (CONCORD_RATELIMIT_DRIVER=memory), never in production. It
// passes porttest.RunRateLimiterSuite like the Valkey driver.
package memory

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the driver name used in CONCORD_RATELIMIT_DRIVER.
const Name = "memory"

// sweepEvery is how many calls pass between removals of ended windows.
const sweepEvery = 1024

type window struct {
	resetAt time.Time
	used    int
}

// Limiter implements ports.RateLimiter with fixed windows.
type Limiter struct {
	clock ports.Clock

	mu      sync.Mutex
	windows map[string]window
	calls   int
}

var _ ports.RateLimiter = (*Limiter)(nil)

// New returns a limiter reading time from clk.
func New(clk ports.Clock) *Limiter {
	return &Limiter{clock: clk, windows: map[string]window{}}
}

// Allow implements ports.RateLimiter.
func (l *Limiter) Allow(ctx context.Context, key string, limit ports.RateLimit, n int) (ports.RateDecision, error) {
	if err := ctx.Err(); err != nil {
		return ports.RateDecision{}, fmt.Errorf("ratelimit memory: %w", err)
	}
	if key == "" || n <= 0 || limit.Limit <= 0 || limit.Window <= 0 || n > limit.Limit {
		return ports.RateDecision{}, model.Invalid("rate_limit", "key, a positive limit and window, and 0 < n <= limit are required")
	}
	now := l.clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweep(now)
	keyWindow, ok := l.windows[key]
	if !ok || !now.Before(keyWindow.resetAt) {
		keyWindow = window{resetAt: now.Add(limit.Window)}
	}
	if keyWindow.used+n > limit.Limit {
		return ports.RateDecision{
			Remaining: max(limit.Limit-keyWindow.used, 0), RetryAfter: keyWindow.resetAt.Sub(now), ResetAt: keyWindow.resetAt,
		}, nil
	}
	keyWindow.used += n
	l.windows[key] = keyWindow
	return ports.RateDecision{Allowed: true, Remaining: limit.Limit - keyWindow.used, ResetAt: keyWindow.resetAt}, nil
}

// sweep drops ended windows now and then so idle keys do not accumulate. It
// must be called with l.mu held.
func (l *Limiter) sweep(now time.Time) {
	l.calls++
	if l.calls%sweepEvery != 0 {
		return
	}
	for k, w := range l.windows {
		if !now.Before(w.resetAt) {
			delete(l.windows, k)
		}
	}
}
