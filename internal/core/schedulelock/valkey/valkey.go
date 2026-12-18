// Package valkey is the Valkey driver of ports.ScheduleLocker
// (CONCORD_RATELIMIT_DRIVER=valkey): one key per schedule, "lock:sched:<id>",
// whose value is the owner and whose time to live is the lock's. It is shared
// by every replica of the core, so two executions of one schedule rarely
// overlap (ARCHITECTURE.md section 4.5); the schedule's lease epoch in
// PostgreSQL stays the authority when a lock is lost to expiry or failover.
//
// It runs on the rate limiter's client (ratelimit/valkey Limiter.Run), so it
// shares that client's connection pool, call timeout and failure breaker, and
// reports an unreachable, slow or failing server as model.ErrUnavailable.
// Acquire and Release are one Lua script each, so the check and the change
// are atomic.
package valkey

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	vk "github.com/valkey-io/valkey-go"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/schedulelock"
)

// Name is the driver name.
const Name = "valkey"

// Runner runs fn with a Valkey client under a timeout and failure breaker
// (ratelimit/valkey *Limiter).
type Runner interface {
	// Run calls fn; every failure that is not the caller's cancellation
	// is model.ErrUnavailable.
	Run(ctx context.Context, fn func(ctx context.Context, c vk.Client) error) error
}

var (
	// KEYS: the lock. ARGV: owner, time to live (ms). Takes the lock when it
	// is free or the owner's already, and sets its time to live either way.
	acquireScript = vk.NewLuaScript(`
local holder = redis.call('GET', KEYS[1])
if holder == false or holder == ARGV[1] then
  redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
  return 1
end
return 0
`)
	// KEYS: the lock. ARGV: owner. Frees the lock only for its owner.
	releaseScript = vk.NewLuaScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`)
)

// Locker implements ports.ScheduleLocker on Valkey. It is safe for
// concurrent use.
type Locker struct {
	run Runner
}

var _ ports.ScheduleLocker = (*Locker)(nil)

// New returns a locker on run's client.
func New(run Runner) (*Locker, error) {
	if run == nil {
		return nil, errors.New("schedule lock valkey: a runner is required")
	}
	return &Locker{run: run}, nil
}

// Acquire implements ports.ScheduleLocker.
func (l *Locker) Acquire(ctx context.Context, key, owner string, ttl time.Duration) (bool, error) {
	if err := schedulelock.Check(key, owner, ttl); err != nil {
		return false, fmt.Errorf("schedule lock valkey: %w", err)
	}
	var acquired bool
	err := l.call(ctx, func(ctx context.Context, client vk.Client) error {
		reply, err := acquireScript.Exec(ctx, client, []string{schedulelock.KeyPrefix + key},
			[]string{owner, strconv.FormatInt(max(ttl.Milliseconds(), 1), 10)}).AsInt64()
		acquired = reply == 1
		if err != nil {
			return fmt.Errorf("schedule lock: acquire: %w", err)
		}
		return nil
	})
	return acquired, err
}

// Release implements ports.ScheduleLocker.
func (l *Locker) Release(ctx context.Context, key, owner string) error {
	if err := schedulelock.CheckOwner(key, owner); err != nil {
		return fmt.Errorf("schedule lock valkey: %w", err)
	}
	return l.call(ctx, func(ctx context.Context, client vk.Client) error {
		return releaseScript.Exec(ctx, client, []string{schedulelock.KeyPrefix + key}, []string{owner}).Error()
	})
}

// call runs fn through the runner; an error fn returns that the runner did
// not classify already is wrapped as model.ErrUnavailable.
func (l *Locker) call(ctx context.Context, fn func(context.Context, vk.Client) error) error {
	err := l.run.Run(ctx, fn)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, model.ErrUnavailable) || ctx.Err() != nil:
		return fmt.Errorf("schedule lock valkey: %w", err)
	default:
		return fmt.Errorf("schedule lock valkey: %w: %w", model.ErrUnavailable, err)
	}
}
