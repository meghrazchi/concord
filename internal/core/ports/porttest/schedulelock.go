package porttest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// ScheduleLockerFactory returns two lockers over the same lock state (two
// replicas of the core) and a function that moves the lock clock forward.
type ScheduleLockerFactory func(t *testing.T) (a, b ports.ScheduleLocker, advance func(time.Duration))

// RunScheduleLockerSuite runs the ports.ScheduleLocker contract.
func RunScheduleLockerSuite(t *testing.T, newLockers ScheduleLockerFactory) {
	t.Helper()
	const (
		key = "sched_01ABC"
		ttl = 30 * time.Second
	)

	t.Run("one owner at a time", func(t *testing.T) {
		t.Parallel()
		first, second, _ := newLockers(t)
		ctx := t.Context()

		got, err := first.Acquire(ctx, key, "run-1", ttl)
		require.NoError(t, err)
		assert.True(t, got, "the first owner takes a free lock")
		got, err = second.Acquire(ctx, key, "run-2", ttl)
		require.NoError(t, err)
		assert.False(t, got, "another owner is refused while the lock is held, from another replica too")
		got, err = first.Acquire(ctx, key, "run-1", ttl)
		require.NoError(t, err)
		assert.True(t, got, "the owner may acquire again")
		other, err := second.Acquire(ctx, "sched_other", "run-2", ttl)
		require.NoError(t, err)
		assert.True(t, other, "locks of other keys are independent")
	})

	t.Run("a lock expires", func(t *testing.T) {
		t.Parallel()
		first, second, advance := newLockers(t)
		ctx := t.Context()
		_, err := first.Acquire(ctx, key, "run-1", ttl)
		require.NoError(t, err)

		advance(ttl - time.Second)
		got, err := second.Acquire(ctx, key, "run-2", ttl)
		require.NoError(t, err)
		assert.False(t, got, "one second before the end")

		advance(time.Second)
		got, err = second.Acquire(ctx, key, "run-2", ttl)
		require.NoError(t, err)
		assert.True(t, got, "a crashed owner's lock ends by itself")
	})

	t.Run("acquiring again extends the lock", func(t *testing.T) {
		t.Parallel()
		first, second, advance := newLockers(t)
		ctx := t.Context()
		_, err := first.Acquire(ctx, key, "run-1", ttl)
		require.NoError(t, err)
		advance(ttl - time.Second)
		_, err = first.Acquire(ctx, key, "run-1", ttl)
		require.NoError(t, err)

		advance(ttl - time.Second)
		got, err := second.Acquire(ctx, key, "run-2", ttl)
		require.NoError(t, err)
		assert.False(t, got, "the extended lock is still held")
	})

	t.Run("only the owner releases", func(t *testing.T) {
		t.Parallel()
		first, second, _ := newLockers(t)
		ctx := t.Context()
		_, err := first.Acquire(ctx, key, "run-1", ttl)
		require.NoError(t, err)

		require.NoError(t, second.Release(ctx, key, "run-2"), "releasing someone else's lock is not an error")
		got, err := second.Acquire(ctx, key, "run-2", ttl)
		require.NoError(t, err)
		assert.False(t, got, "and does not free it")

		require.NoError(t, first.Release(ctx, key, "run-1"))
		got, err = second.Acquire(ctx, key, "run-2", ttl)
		require.NoError(t, err)
		assert.True(t, got, "the owner's release frees the lock")
		require.NoError(t, first.Release(ctx, "never-held", "run-1"), "releasing a lock nobody holds")
	})

	t.Run("rejects bad arguments", func(t *testing.T) {
		t.Parallel()
		first, _, _ := newLockers(t)
		ctx := t.Context()
		for name, call := range map[string]func() error{
			"an empty key":       func() error { _, err := first.Acquire(ctx, "", "run-1", ttl); return err },    //nolint:wrapcheck // the error is the result under test
			"an empty owner":     func() error { _, err := first.Acquire(ctx, key, "", ttl); return err },        //nolint:wrapcheck // the error is the result under test
			"no ttl":             func() error { _, err := first.Acquire(ctx, key, "run-1", 0); return err },     //nolint:wrapcheck // the error is the result under test
			"a key with a space": func() error { _, err := first.Acquire(ctx, "a b", "run-1", ttl); return err }, //nolint:wrapcheck // the error is the result under test
			"release, empty key": func() error { return first.Release(ctx, "", "run-1") },
		} {
			require.ErrorIs(t, call(), model.ErrInvalid, name)
		}
	})
}
