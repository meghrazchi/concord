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
	ttl := model.IdempotencyTTL

	t.Run("reserve, duplicate in flight, complete and replay", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()

		rec, reserved, err := s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(0), ttl)
		require.NoError(t, err)
		assert.True(t, reserved)
		assert.Equal(t, model.IdempotencyInProgress, rec.State)
		assert.Equal(t, hashA, rec.RequestHash)
		sameTime(t, at(0), rec.CreatedAt)
		sameTime(t, at(0).Add(ttl), rec.ExpiresAt)

		rec, reserved, err = s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(1), ttl)
		require.NoError(t, err)
		assert.False(t, reserved)
		assert.Equal(t, model.IdempotencyInProgress, rec.State, "concurrent duplicate sees in-progress")

		require.NoError(t, s.Idempotency.Complete(ctx, org.ID, "SendMessage", "k1", "msg_X", []byte(`{"id":"msg_X"}`), at(2)))
		require.ErrorIs(t, s.Idempotency.Complete(ctx, org.ID, "SendMessage", "k1", "msg_Y", nil, at(3)), model.ErrConflict)

		rec, reserved, err = s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(4), ttl)
		require.NoError(t, err)
		assert.False(t, reserved)
		assert.Equal(t, model.IdempotencyCompleted, rec.State)
		assert.Equal(t, "msg_X", rec.ResourceID)
		assert.JSONEq(t, `{"id":"msg_X"}`, string(rec.Response))
		require.ErrorIs(t, s.Idempotency.Release(ctx, org.ID, "SendMessage", "k1"), model.ErrConflict,
			"completed results are never released")
	})

	t.Run("different request with same key conflicts", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		_, _, err := s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(0), ttl)
		require.NoError(t, err)
		_, _, err = s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashB, at(1), ttl)
		require.ErrorIs(t, err, model.ErrIdempotencyConflict)
	})

	t.Run("keys are scoped by operation and organization", func(t *testing.T) {
		s := newStores(t)
		a, b := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		_, reserved, err := s.Idempotency.Reserve(ctx, a.ID, "SendMessage", "k1", hashA, at(0), ttl)
		require.NoError(t, err)
		require.True(t, reserved)
		_, reserved, err = s.Idempotency.Reserve(ctx, a.ID, "CreateDomain", "k1", hashB, at(0), ttl)
		require.NoError(t, err)
		assert.True(t, reserved, "another operation")
		_, reserved, err = s.Idempotency.Reserve(ctx, b.ID, "SendMessage", "k1", hashB, at(0), ttl)
		require.NoError(t, err)
		assert.True(t, reserved, "another organization")

		require.ErrorIs(t, s.Idempotency.Complete(ctx, b.ID, "SendMessage", "missing", "x", nil, at(1)), model.ErrNotFound)
		require.NoError(t, s.Idempotency.Complete(ctx, b.ID, "SendMessage", "k1", "x", nil, at(1)))
		rec, _, err := s.Idempotency.Reserve(ctx, a.ID, "SendMessage", "k1", hashA, at(2), ttl)
		require.NoError(t, err)
		assert.Equal(t, model.IdempotencyInProgress, rec.State, "org B completing its key does not touch org A's")
	})

	t.Run("release allows retry", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		_, _, err := s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(0), ttl)
		require.NoError(t, err)
		require.NoError(t, s.Idempotency.Release(ctx, org.ID, "SendMessage", "k1"))
		require.ErrorIs(t, s.Idempotency.Release(ctx, org.ID, "SendMessage", "k1"), model.ErrNotFound)
		_, reserved, err := s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashB, at(1), ttl)
		require.NoError(t, err)
		assert.True(t, reserved, "a released key may be reused with another request")
	})

	t.Run("expired records are replaced", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		_, _, err := s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashA, at(0), time.Minute)
		require.NoError(t, err)
		require.NoError(t, s.Idempotency.Complete(ctx, org.ID, "SendMessage", "k1", "msg_X", nil, at(1)))
		rec, reserved, err := s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k1", hashB, at(60), time.Minute)
		require.NoError(t, err)
		assert.True(t, reserved)
		assert.Equal(t, hashB, rec.RequestHash)
		assert.Equal(t, model.IdempotencyInProgress, rec.State)

		_, _, err = s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k2", hashA, at(0), time.Minute)
		require.NoError(t, err)
		require.ErrorIs(t, s.Idempotency.Complete(ctx, org.ID, "SendMessage", "k2", "x", nil, at(61)), model.ErrNotFound,
			"an expired reservation cannot be completed")
	})

	t.Run("invalid input", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		_, _, err := s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "", hashA, at(0), ttl)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, _, err = s.Idempotency.Reserve(ctx, org.ID, "", "k", hashA, at(0), ttl)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, _, err = s.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k", hashA, at(0), 0)
		require.ErrorIs(t, err, model.ErrInvalid)
	})
}
