package smtpd

import (
	"context"
	"sync"
	"time"
)

// connCounts counts open connections per key (client IP or credential ID)
// and refuses a key that already holds max of them. Memory is bounded by the
// number of open connections: a key is forgotten when its count drops to
// zero. It is safe for concurrent use.
type connCounts struct {
	mu  sync.Mutex
	max int
	n   map[string]int
}

func newConnCounts(maxPerKey int) *connCounts {
	return &connCounts{max: maxPerKey, n: make(map[string]int)}
}

// acquire takes a slot for key and reports whether one was free.
func (c *connCounts) acquire(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n[key] >= c.max {
		return false
	}
	c.n[key]++
	return true
}

// release frees a slot taken by acquire.
func (c *connCounts) release(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch n := c.n[key]; {
	case n > 1:
		c.n[key] = n - 1
	default:
		delete(c.n, key)
	}
}

// len returns the number of keys holding at least one slot.
func (c *connCounts) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.n)
}

// activity counts work in progress (DATA transfers, which go-smtp runs on
// their own goroutine for BDAT) so that Shutdown can wait for it. Unlike
// sync.WaitGroup, begin may be called while another goroutine waits.
type activity struct {
	mu   sync.Mutex
	n    int
	idle chan struct{} // closed while n == 0
}

func newActivity() *activity {
	a := &activity{idle: make(chan struct{})}
	close(a.idle)
	return a
}

func (a *activity) begin() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.n == 0 {
		a.idle = make(chan struct{})
	}
	a.n++
}

func (a *activity) end() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.n--
	if a.n == 0 {
		close(a.idle)
	}
}

// wait returns once no work is in progress, or ctx's error when it ends
// first.
func (a *activity) wait(ctx context.Context) error {
	a.mu.Lock()
	idle := a.idle
	a.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err() //nolint:wrapcheck // returned as is by Shutdown, like go-smtp's
	}
}

// earliest returns the earlier of two deadlines, where the zero time means
// no deadline.
func earliest(a, b time.Time) time.Time {
	switch {
	case a.IsZero():
		return b
	case b.IsZero() || a.Before(b):
		return a
	default:
		return b
	}
}
