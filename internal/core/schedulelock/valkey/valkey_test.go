package valkey_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vk "github.com/valkey-io/valkey-go"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	ratevalkey "github.com/meghrazchi/concord/internal/core/ratelimit/valkey"
	"github.com/meghrazchi/concord/internal/core/schedulelock/valkey"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

func newLocker(t *testing.T, addr string) *valkey.Locker {
	t.Helper()
	limiter, err := ratevalkey.New(ratevalkey.Config{URL: "valkey://" + addr, Timeout: 5 * time.Second}, clock.NewManual(time.Now()))
	require.NoError(t, err)
	t.Cleanup(limiter.Close)
	locker, err := valkey.New(limiter)
	require.NoError(t, err)
	return locker
}

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunScheduleLockerSuite(t, func(t *testing.T) (ports.ScheduleLocker, ports.ScheduleLocker, func(time.Duration)) {
		t.Helper()
		server := miniredis.RunT(t)
		return newLocker(t, server.Addr()), newLocker(t, server.Addr()), server.FastForward
	})
}

func TestNew_requiresARunner(t *testing.T) {
	t.Parallel()

	_, err := valkey.New(nil)

	require.Error(t, err)
}

func TestLocker_keyAndOwnerAreStoredUnderTheDocumentedKey(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	locker := newLocker(t, server.Addr())

	got, err := locker.Acquire(t.Context(), "sch_1", "run-1", time.Minute)

	require.NoError(t, err)
	assert.True(t, got)
	value, err := server.Get("lock:sched:sch_1")
	require.NoError(t, err)
	assert.Equal(t, "run-1", value)
	assert.InDelta(t, time.Minute.Seconds(), server.TTL("lock:sched:sch_1").Seconds(), 1)
}

type failingRunner struct{ err error }

func (f failingRunner) Run(context.Context, func(context.Context, vk.Client) error) error {
	return f.err
}

func TestLocker_aServerThatFailsIsUnavailable(t *testing.T) {
	t.Parallel()
	for name, runner := range map[string]failingRunner{
		"an error of the runner":       {err: model.ErrUnavailable},
		"an error the runner left raw": {err: errors.New("connection reset")},
	} {
		locker, err := valkey.New(runner)
		require.NoError(t, err)

		_, acquireErr := locker.Acquire(t.Context(), "sch_1", "run-1", time.Minute)
		releaseErr := locker.Release(t.Context(), "sch_1", "run-1")

		require.ErrorIs(t, acquireErr, model.ErrUnavailable, name)
		require.ErrorIs(t, releaseErr, model.ErrUnavailable, name)
	}
}

func TestLocker_aCanceledCallerIsNotReportedAsAnOutage(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	locker, err := valkey.New(failingRunner{err: context.Canceled})
	require.NoError(t, err)

	_, err = locker.Acquire(ctx, "sch_1", "run-1", time.Minute)

	require.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, model.ErrUnavailable)
}
