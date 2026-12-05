package httpapi

import (
	"math"
	"sync"
	"time"
)

// RateLimit configures the per-credential token bucket.
type RateLimit struct {
	// Rate is the sustained number of requests per second.
	Rate float64
	// Burst is the bucket size.
	Burst int
}

// DefaultRateLimit is used when Options.RateLimit is the zero value.
var DefaultRateLimit = RateLimit{Rate: 50, Burst: 100}

const maxLimiterKeys = 10000

const overflowKey = "overflow"

type bucket struct {
	tokens float64
	last   time.Time
}

type limiter struct {
	mu      sync.Mutex
	cfg     RateLimit
	now     func() time.Time
	buckets map[string]*bucket
}

func newLimiter(cfg RateLimit, now func() time.Time) *limiter {
	return &limiter{cfg: cfg, now: now, buckets: make(map[string]*bucket)}
}

// decision is the outcome of one rate-limit check.
type decision struct {
	allowed    bool
	limit      int
	remaining  int
	resetSecs  int // seconds until the bucket is full again
	retryAfter int // seconds until one token is available (when denied)
}

func (l *limiter) allow(key string) decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= maxLimiterKeys {
			l.sweep(now)
		}
		if len(l.buckets) >= maxLimiterKeys {
			key = overflowKey
			b, ok = l.buckets[key]
		}
		if !ok {
			b = &bucket{tokens: float64(l.cfg.Burst), last: now}
			l.buckets[key] = b
		}
	}
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens = math.Min(float64(l.cfg.Burst), b.tokens+el*l.cfg.Rate)
		b.last = now
	}
	d := decision{limit: l.cfg.Burst}
	if b.tokens >= 1 {
		b.tokens--
		d.allowed = true
	} else {
		d.retryAfter = max(1, int(math.Ceil((1-b.tokens)/l.cfg.Rate)))
	}
	d.remaining = int(math.Floor(b.tokens))
	d.resetSecs = int(math.Ceil((float64(l.cfg.Burst) - b.tokens) / l.cfg.Rate))
	return d
}

// sweep drops buckets that have refilled completely. Callers hold l.mu.
func (l *limiter) sweep(now time.Time) {
	for k, b := range l.buckets {
		if b.tokens+now.Sub(b.last).Seconds()*l.cfg.Rate >= float64(l.cfg.Burst) {
			delete(l.buckets, k)
		}
	}
}
