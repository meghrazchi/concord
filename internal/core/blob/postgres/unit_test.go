package postgres_test

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	blobpg "github.com/meghrazchi/concord/internal/core/blob/postgres"
	"github.com/meghrazchi/concord/internal/core/model"
	storepg "github.com/meghrazchi/concord/internal/core/store/postgres"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// unreachable is a server nothing listens on (connection refused at once).
const unreachable = "postgres://concord_app:secret-pw@127.0.0.1:1/concord?connect_timeout=2&sslmode=disable"

func offline(t *testing.T, timeout time.Duration) *blobpg.Store {
	t.Helper()
	pool, err := storepg.OpenPool(t.Context(), storepg.PoolConfig{URL: unreachable})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return blobpg.New(pool, clock.Real{}, timeout)
}

func orgID(t *testing.T) model.OrgID {
	t.Helper()
	uuid, err := model.NewUUIDv7(time.Now(), rand.Reader)
	require.NoError(t, err)
	return model.NewOrgID(uuid)
}

// TestValidationNeedsNoDatabase checks that invalid arguments are refused
// before any query.
func TestValidationNeedsNoDatabase(t *testing.T) {
	t.Parallel()
	store := offline(t, 0)
	org := orgID(t)
	ctx := t.Context()

	putCases := map[string]struct {
		org      model.OrgID
		key      string
		body     string
		maxBytes int64
		want     error
	}{
		"empty org":     {"", "k", "x", 10, model.ErrInvalid},
		"malformed org": {"org_nope", "k", "x", 10, model.ErrInvalid},
		"zero max":      {org, "k", "x", 0, model.ErrInvalid},
		"empty key":     {org, "", "x", 10, model.ErrInvalid},
		"traversal key": {org, "../etc", "x", 10, model.ErrInvalid},
		"too large":     {org, "k", "12345678901", 10, model.ErrInvalid},
		"offline":       {org, "k", "x", 10, model.ErrUnavailable},
	}
	for name, tc := range putCases {
		t.Run("put "+name, func(t *testing.T) {
			t.Parallel()
			n, err := store.Put(ctx, tc.org, tc.key, strings.NewReader(tc.body), tc.maxBytes)
			require.ErrorIs(t, err, tc.want)
			assert.Zero(t, n)
			assert.NotContains(t, err.Error(), "secret-pw")
		})
	}

	boom := errors.New("boom")
	_, err := store.Put(ctx, org, "k", iotest.ErrReader(boom), 10)
	require.ErrorIs(t, err, boom, "a failing reader stores nothing")

	lookupCases := map[string]struct {
		org  model.OrgID
		key  string
		want error
	}{
		"empty org":     {"", "k", model.ErrNotFound},
		"malformed org": {"org_nope", "k", model.ErrNotFound},
		"bad key":       {org, "", model.ErrInvalid},
		"offline":       {org, "k", model.ErrUnavailable},
	}
	for name, tc := range lookupCases {
		t.Run("lookup "+name, func(t *testing.T) {
			t.Parallel()
			rc, err := store.Get(ctx, tc.org, tc.key)
			require.ErrorIs(t, err, tc.want)
			assert.Nil(t, rc)
			require.ErrorIs(t, store.Delete(ctx, tc.org, tc.key), tc.want)
		})
	}
}

func TestCanceledContext(t *testing.T) {
	t.Parallel()
	store := offline(t, time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	org := orgID(t)
	_, err := store.Put(ctx, org, "k", strings.NewReader("x"), 10)
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.Get(ctx, org, "k")
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, store.Delete(ctx, org, "k"), context.Canceled)
}
