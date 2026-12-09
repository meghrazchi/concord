package porttest

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

// RunIdempotencyStoreSuite checks ports.IdempotencyStore.
func RunIdempotencyStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()
	hashA := model.RequestHash(sha256.Sum256([]byte("request A")))
	hashB := model.RequestHash(sha256.Sum256([]byte("request B")))
	lease := model.IdempotencyLease
	retention := model.IdempotencyTTL

	t.Run("reserve, duplicate in flight, complete and replay", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()

		res, reserved, err := stores.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(0), lease)
		require.NoError(t, err)
		assert.True(t, reserved)
		assert.Equal(t, org.ID, res.OrgID)
		assert.Equal(t, "SendMessage", res.Operation)
		assert.Equal(t, "k1", res.Key)
		assert.Equal(t, model.IdempotencyInProgress, res.State)
		assert.Equal(t, hashA, res.RequestHash)
		sameTime(t, at(0), res.CreatedAt)
		sameTime(t, at(0).Add(lease), res.ExpiresAt, "an in-progress record lives for the lease")

		rec, reserved, err := stores.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(1), lease)
		require.NoError(t, err)
		assert.False(t, reserved)
		assert.Equal(t, model.IdempotencyInProgress, rec.State, "concurrent duplicate sees in-progress")

		require.NoError(t, stores.Idempotency.Complete(ctx, org.ID, res, "msg_X", []byte(`{"id":"msg_X"}`), at(2), retention))
		require.ErrorIs(t, stores.Idempotency.Complete(ctx, org.ID, res, "msg_Y", nil, at(3), retention), model.ErrConflict)

		rec, reserved, err = stores.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(4), lease)
		require.NoError(t, err)
		assert.False(t, reserved)
		assert.Equal(t, model.IdempotencyCompleted, rec.State)
		assert.Equal(t, "msg_X", rec.ResourceID)
		assert.JSONEq(t, `{"id":"msg_X"}`, string(rec.Response))
		sameTime(t, at(2).Add(retention), rec.ExpiresAt, "retention counts from completion")
		require.ErrorIs(t, stores.Idempotency.Release(ctx, org.ID, res), model.ErrConflict,
			"completed results are never released")
	})

	t.Run("concurrent reservations are atomic", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		type result struct {
			rec      model.IdempotencyRecord
			reserved bool
			err      error
		}
		results := race(raceCount, func(int) result {
			rec, reserved, err := s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "same", hashA, at(0), lease)
			return result{rec, reserved, err}
		})
		wins := 0
		for i := range results {
			r := &results[i]
			require.NoError(t, r.err)
			assert.Equal(t, model.IdempotencyInProgress, r.rec.State)
			if r.reserved {
				wins++
			}
		}
		assert.Equal(t, 1, wins, "exactly one concurrent Reserve gets reserved == true")
	})

	t.Run("different request with same key conflicts", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		_, _, err := s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(0), lease)
		require.NoError(t, err)
		_, _, err = s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashB, at(1), lease)
		require.ErrorIs(t, err, model.ErrIdempotencyConflict)
	})

	t.Run("keys are scoped by operation and organization", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		_, reserved, err := stores.Idempotency.Reserve(ctx, orgA.ID, "SendMessage", "k1", hashA, at(0), lease)
		require.NoError(t, err)
		require.True(t, reserved)
		_, reserved, err = stores.Idempotency.Reserve(ctx, orgA.ID, "CreateDomain", "k1", hashB, at(0), lease)
		require.NoError(t, err)
		assert.True(t, reserved, "another operation")
		resB, reserved, err := stores.Idempotency.Reserve(ctx, orgB.ID, "SendMessage", "k1", hashB, at(0), lease)
		require.NoError(t, err)
		assert.True(t, reserved, "another organization")

		missing := resB
		missing.Key = "missing"
		require.ErrorIs(t, stores.Idempotency.Complete(ctx, orgB.ID, missing, "x", nil, at(1), retention), model.ErrNotFound)
		require.NoError(t, stores.Idempotency.Complete(ctx, orgB.ID, resB, "x", nil, at(1), retention))
		rec, _, err := stores.Idempotency.Reserve(ctx, orgA.ID, "SendMessage", "k1", hashA, at(2), lease)
		require.NoError(t, err)
		assert.Equal(t, model.IdempotencyInProgress, rec.State, "org B completing its key does not touch org A's")

		require.ErrorIs(t, stores.Idempotency.Complete(ctx, orgA.ID, resB, "x", nil, at(3), retention), model.ErrInvalid,
			"a reservation of another organization")
		require.ErrorIs(t, stores.Idempotency.Release(ctx, orgA.ID, resB), model.ErrInvalid)
	})

	t.Run("release allows retry", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		res, _, err := s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(0), lease)
		require.NoError(t, err)
		require.NoError(t, s.Idempotency.Release(ctx, org.ID, res))
		require.ErrorIs(t, s.Idempotency.Release(ctx, org.ID, res), model.ErrNotFound)
		require.ErrorIs(t, s.Idempotency.Complete(ctx, org.ID, res, "x", nil, at(1), retention), model.ErrNotFound,
			"a released reservation cannot be completed")
		_, reserved, err := s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashB, at(1), lease)
		require.NoError(t, err)
		assert.True(t, reserved, "a released key may be reused with another request")
	})

	t.Run("a stale reservation is taken over after its lease", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		stale, _, err := stores.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(0), time.Minute)
		require.NoError(t, err)
		rec, reserved, err := stores.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(59), time.Minute)
		require.NoError(t, err)
		assert.False(t, reserved, "still blocked within the lease")
		assert.Equal(t, model.IdempotencyInProgress, rec.State)

		retry, reserved, err := stores.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(60), time.Minute)
		require.NoError(t, err)
		require.True(t, reserved, "the retry takes the key over once the lease ended")
		sameTime(t, at(60), retry.CreatedAt)

		require.ErrorIs(t, stores.Idempotency.Complete(ctx, org.ID, stale, "msg_stale", nil, at(61), retention), model.ErrNotFound,
			"the stale request cannot complete the retry's reservation")
		require.ErrorIs(t, stores.Idempotency.Release(ctx, org.ID, stale), model.ErrNotFound,
			"the stale request cannot release the retry's reservation")
		require.NoError(t, stores.Idempotency.Complete(ctx, org.ID, retry, "msg_retry", nil, at(62), retention))
		rec, _, err = stores.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(63), time.Minute)
		require.NoError(t, err)
		assert.Equal(t, "msg_retry", rec.ResourceID)
	})

	t.Run("completion starts the retention period", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		res, _, err := stores.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(0), time.Minute)
		require.NoError(t, err)
		require.NoError(t, stores.Idempotency.Complete(ctx, org.ID, res, "msg_X", nil, at(30), time.Hour))

		rec, reserved, err := stores.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(30).Add(59*time.Minute), time.Minute)
		require.NoError(t, err)
		assert.False(t, reserved, "replayed long after the lease")
		assert.Equal(t, model.IdempotencyCompleted, rec.State)
		_, _, err = stores.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashB, at(30).Add(59*time.Minute), time.Minute)
		require.ErrorIs(t, err, model.ErrIdempotencyConflict)

		rec, reserved, err = stores.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashB, at(30).Add(time.Hour), time.Minute)
		require.NoError(t, err)
		assert.True(t, reserved, "forgotten after the retention")
		assert.Equal(t, hashB, rec.RequestHash)
		assert.Equal(t, model.IdempotencyInProgress, rec.State)
	})

	t.Run("an expired reservation cannot be completed", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		res, _, err := s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k2", hashA, at(0), time.Minute)
		require.NoError(t, err)
		require.ErrorIs(t, s.Idempotency.Complete(ctx, org.ID, res, "x", nil, at(60), retention), model.ErrNotFound)
		require.NoError(t, s.Idempotency.Release(ctx, org.ID, res), "an expired lease that was not taken over can be released")
	})

	t.Run("invalid input", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		_, _, err := stores.Idempotency.Reserve(ctx, org.ID, "SendMessage", "", hashA, at(0), lease)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, _, err = stores.Idempotency.Reserve(ctx, org.ID, "", "k", hashA, at(0), lease)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, _, err = stores.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k", hashA, at(0), 0)
		require.ErrorIs(t, err, model.ErrInvalid)

		res, _, err := stores.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k", hashA, at(0), lease)
		require.NoError(t, err)
		require.ErrorIs(t, stores.Idempotency.Complete(ctx, org.ID, res, "x", nil, at(1), 0), model.ErrInvalid)
		require.ErrorIs(t, stores.Idempotency.Complete(ctx, "", res, "x", nil, at(1), retention), model.ErrInvalid)
		require.ErrorIs(t, stores.Idempotency.Release(ctx, "", res), model.ErrInvalid)
	})
}
