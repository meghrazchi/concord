package mailimport

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLimiterSpacesUnits(t *testing.T) {
	t.Parallel()
	fake := newFakeClock()
	limiter := NewLimiter(5, fake.clock()) // 5 per second: 200 ms apart
	for range 4 {
		require.NoError(t, limiter.Wait(t.Context(), 1))
	}
	assert.Equal(t, []time.Duration{200 * time.Millisecond, 200 * time.Millisecond, 200 * time.Millisecond}, fake.sleeps,
		"the first unit does not wait")
}

func TestLimiterChargesByCost(t *testing.T) {
	t.Parallel()
	fake := newFakeClock()
	limiter := NewLimiter(1000, fake.clock()) // 1000 bytes per second
	require.NoError(t, limiter.Wait(t.Context(), 500))
	require.NoError(t, limiter.Wait(t.Context(), 2000))
	require.NoError(t, limiter.Wait(t.Context(), 1))
	assert.Equal(t, []time.Duration{500 * time.Millisecond, 2 * time.Second}, fake.sleeps)
}

func TestLimiterDoesNotWaitWhenTimeHasPassed(t *testing.T) {
	t.Parallel()
	fake := newFakeClock()
	limiter := NewLimiter(1, fake.clock())
	require.NoError(t, limiter.Wait(t.Context(), 1))
	fake.now = fake.now.Add(5 * time.Second)
	require.NoError(t, limiter.Wait(t.Context(), 1))
	assert.Empty(t, fake.sleeps)
}

func TestLimiterUnlimited(t *testing.T) {
	t.Parallel()
	for _, rate := range []float64{0, -1} {
		fake := newFakeClock()
		limiter := NewLimiter(rate, fake.clock())
		for range 10 {
			require.NoError(t, limiter.Wait(t.Context(), 1_000_000))
		}
		assert.Empty(t, fake.sleeps)
	}
}

func TestLimiterStopsOnCancellation(t *testing.T) {
	t.Parallel()
	limiter := NewLimiter(1, RealClock())
	require.NoError(t, limiter.Wait(t.Context(), 1))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, limiter.Wait(ctx, 1), context.Canceled)
}

func TestSleepContext(t *testing.T) {
	t.Parallel()
	require.NoError(t, sleepContext(t.Context(), time.Millisecond))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, sleepContext(ctx, time.Hour), context.Canceled)
}

func TestRetryBacksOffExponentiallyUpToTheCap(t *testing.T) {
	t.Parallel()
	fake := newFakeClock()
	backoff := Backoff{Initial: time.Second, Max: 5 * time.Second, Attempts: 6}
	var observed []time.Duration
	calls := 0
	err := retry(t.Context(), backoff, fake.clock(),
		func(_ int, delay time.Duration, _ *TransientError) { observed = append(observed, delay) },
		func(int) error {
			calls++
			return &TransientError{Err: errors.New("throttled"), Throttled: true}
		})
	var transient *TransientError
	require.ErrorAs(t, err, &transient, "the last transient error is returned")
	assert.Equal(t, 6, calls)
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	assert.Equal(t, want, fake.sleeps)
	assert.Equal(t, want, observed)
}

func TestRetryStopsOnSuccess(t *testing.T) {
	t.Parallel()
	fake := newFakeClock()
	var attempts []int
	err := retry(t.Context(), DefaultBackoff(), fake.clock(), nil, func(attempt int) error {
		attempts = append(attempts, attempt)
		if attempt < 2 {
			return &TransientError{Err: errors.New("connection reset")}
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []int{0, 1, 2}, attempts)
	assert.Equal(t, []time.Duration{2 * time.Second, 4 * time.Second}, fake.sleeps)
}

func TestRetryDoesNotRepeatPermanentErrors(t *testing.T) {
	t.Parallel()
	fake := newFakeClock()
	permanent := errors.New("NO [AUTHENTICATIONFAILED]")
	calls := 0
	err := retry(t.Context(), DefaultBackoff(), fake.clock(), nil, func(int) error {
		calls++
		return permanent
	})
	require.ErrorIs(t, err, permanent)
	assert.Equal(t, 1, calls)
	assert.Empty(t, fake.sleeps)
}

func TestRetryStopsWhenCancelledDuringBackoff(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	fake := newFakeClock()
	clock := fake.clock()
	clock.Sleep = func(context.Context, time.Duration) error {
		cancel()
		return ctx.Err()
	}
	err := retry(ctx, DefaultBackoff(), clock, nil, func(int) error {
		return &TransientError{Err: errors.New("BYE")}
	})
	require.ErrorIs(t, err, context.Canceled)
}

func TestTransientErrorUnwraps(t *testing.T) {
	t.Parallel()
	cause := errors.New("BYE")
	err := &TransientError{Err: cause}
	require.ErrorIs(t, err, cause)
	assert.Contains(t, err.Error(), "BYE")
}
