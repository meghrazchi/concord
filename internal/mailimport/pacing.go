package mailimport

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Clock is the time source of pacing and backoff; tests replace it.
type Clock struct {
	Now   func() time.Time
	Sleep func(ctx context.Context, delay time.Duration) error
}

// RealClock uses the wall clock and a context-aware sleep.
func RealClock() Clock {
	return Clock{Now: time.Now, Sleep: sleepContext}
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("wait interrupted: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

// Limiter paces a stream of work to a fixed rate. Each Wait returns when the
// cost of the previous call has elapsed, so a rate of 5 per second spaces
// units 200 ms apart and the first call never waits. A rate of zero or less
// is unlimited. It is used by one goroutine.
type Limiter struct {
	perSecond float64
	clock     Clock
	next      time.Time
}

// NewLimiter paces to perSecond units per second.
func NewLimiter(perSecond float64, clock Clock) *Limiter {
	return &Limiter{perSecond: perSecond, clock: clock}
}

// Wait blocks until units of work may start, then books their cost.
func (l *Limiter) Wait(ctx context.Context, units float64) error {
	if l.perSecond <= 0 {
		return nil
	}
	now := l.clock.Now()
	start := now
	if l.next.After(now) {
		start = l.next
		if err := l.clock.Sleep(ctx, start.Sub(now)); err != nil {
			return err
		}
	}
	l.next = start.Add(time.Duration(units / l.perSecond * float64(time.Second)))
	return nil
}

// Backoff is the retry schedule for transient server errors: the delay
// starts at Initial and doubles up to Max, for at most Attempts tries.
type Backoff struct {
	Initial  time.Duration
	Max      time.Duration
	Attempts int
}

// DefaultBackoff waits 2 s, 4 s, 8 s ... up to 5 minutes, six tries in all.
func DefaultBackoff() Backoff {
	return Backoff{Initial: 2 * time.Second, Max: 5 * time.Minute, Attempts: 6}
}

// retryObserver is told about each retry (for the progress output).
type retryObserver func(attempt int, delay time.Duration, err *TransientError)

// retry runs operation, repeating it after a backoff while it fails with a
// TransientError. Other errors, and the last transient one, are returned.
// operation receives the attempt number, starting at zero.
func retry(ctx context.Context, backoff Backoff, clock Clock, observe retryObserver, operation func(attempt int) error) error {
	delay := backoff.Initial
	for attempt := 0; ; attempt++ {
		err := operation(attempt)
		var transient *TransientError
		if err == nil || !errors.As(err, &transient) || attempt+1 >= backoff.Attempts {
			return err
		}
		if observe != nil {
			observe(attempt+1, delay, transient)
		}
		if sleepErr := clock.Sleep(ctx, delay); sleepErr != nil {
			return sleepErr
		}
		delay = min(delay*2, backoff.Max)
	}
}
