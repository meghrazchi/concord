// Package memory is the in-memory driver of ports.ScheduleLocker. The locks
// live in the process, so it excludes callers of one process only: use it for
// tests and local development (CONCORD_RATELIMIT_DRIVER=memory selects it),
// never with more than one core replica. It passes
// porttest.RunScheduleLockerSuite like the Valkey driver.
package memory

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/schedulelock"
)

// Name is the driver name.
const Name = "memory"

type lock struct {
	owner   string
	expires time.Time
}

// Locker implements ports.ScheduleLocker in memory. It is safe for
// concurrent use.
type Locker struct {
	clock ports.Clock

	mu    sync.Mutex
	locks map[string]lock
}

var _ ports.ScheduleLocker = (*Locker)(nil)

// New returns a locker that reads time from clk.
func New(clk ports.Clock) *Locker {
	return &Locker{clock: clk, locks: map[string]lock{}}
}

// Acquire implements ports.ScheduleLocker.
func (l *Locker) Acquire(ctx context.Context, key, owner string, ttl time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("schedule lock memory: %w", err)
	}
	if err := schedulelock.Check(key, owner, ttl); err != nil {
		return false, fmt.Errorf("schedule lock memory: %w", err)
	}
	now := l.clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if held, ok := l.locks[key]; ok && held.owner != owner && now.Before(held.expires) {
		return false, nil
	}
	l.locks[key] = lock{owner: owner, expires: now.Add(ttl)}
	return true, nil
}

// Release implements ports.ScheduleLocker.
func (l *Locker) Release(ctx context.Context, key, owner string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("schedule lock memory: %w", err)
	}
	if err := schedulelock.CheckOwner(key, owner); err != nil {
		return fmt.Errorf("schedule lock memory: %w", err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if held, ok := l.locks[key]; ok && held.owner == owner {
		delete(l.locks, key)
	}
	return nil
}
