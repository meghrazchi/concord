package mailstore_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/mailstore"
	"github.com/meghrazchi/concord/internal/inbox/mailstore/mailstoretest"
)

func TestMemorySuite(t *testing.T) {
	t.Parallel()
	mailstoretest.Run(t, func(*testing.T) (mailstore.Store, func(mailstore.Principal)) {
		m := mailstore.NewMemory()
		return m, m.AddUnmanaged
	})
}

func TestMemoryHelpers(t *testing.T) {
	t.Parallel()
	store := mailstore.NewMemory()
	store.AddUnmanaged(mailstore.Principal{Kind: mailstore.KindAccount, Name: "Admin"})
	_, ok := store.Unmanaged("admin")
	assert.True(t, ok)
	boom := errors.New("boom")
	store.Fail = func(op, _ string) error {
		if op == "list" {
			return boom
		}
		return nil
	}
	_, err := store.List(t.Context())
	require.ErrorIs(t, err, boom)
	require.NoError(t, store.Create(t.Context(), mailstore.Principal{Kind: mailstore.KindDomain, Name: "x.test"}))
	_, ok = store.Get(mailstore.KindDomain, "X.test")
	assert.True(t, ok)
	assert.Equal(t, 1, store.Calls())
	require.ErrorIs(t, store.Create(t.Context(), mailstore.Principal{Kind: mailstore.KindDomain}), mailstore.ErrRejected)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, store.Create(ctx, mailstore.Principal{}), mailstore.ErrUnavailable)
	require.ErrorIs(t, store.Update(ctx, mailstore.Principal{}), mailstore.ErrUnavailable)
	require.ErrorIs(t, store.Delete(ctx, mailstore.KindDomain, "x"), mailstore.ErrUnavailable)
	_, err = store.List(ctx)
	require.ErrorIs(t, err, mailstore.ErrUnavailable)
}

func TestClass(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "not_found", mailstore.Class(mailstore.ErrNotFound))
	assert.Equal(t, "conflict", mailstore.Class(mailstore.ErrConflict))
	assert.Equal(t, "rejected", mailstore.Class(mailstore.ErrRejected))
	assert.Equal(t, "unavailable", mailstore.Class(errors.New("x")))
}
