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
	m := mailstore.NewMemory()
	m.AddUnmanaged(mailstore.Principal{Kind: mailstore.KindAccount, Name: "Admin"})
	_, ok := m.Unmanaged("admin")
	assert.True(t, ok)
	boom := errors.New("boom")
	m.Fail = func(op, _ string) error {
		if op == "list" {
			return boom
		}
		return nil
	}
	_, err := m.List(t.Context())
	require.ErrorIs(t, err, boom)
	require.NoError(t, m.Create(t.Context(), mailstore.Principal{Kind: mailstore.KindDomain, Name: "x.test"}))
	_, ok = m.Get(mailstore.KindDomain, "X.test")
	assert.True(t, ok)
	assert.Equal(t, 1, m.Calls())
	require.ErrorIs(t, m.Create(t.Context(), mailstore.Principal{Kind: mailstore.KindDomain}), mailstore.ErrRejected)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, m.Create(ctx, mailstore.Principal{}), mailstore.ErrUnavailable)
	require.ErrorIs(t, m.Update(ctx, mailstore.Principal{}), mailstore.ErrUnavailable)
	require.ErrorIs(t, m.Delete(ctx, mailstore.KindDomain, "x"), mailstore.ErrUnavailable)
	_, err = m.List(ctx)
	require.ErrorIs(t, err, mailstore.ErrUnavailable)
}

func TestClass(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "not_found", mailstore.Class(mailstore.ErrNotFound))
	assert.Equal(t, "conflict", mailstore.Class(mailstore.ErrConflict))
	assert.Equal(t, "rejected", mailstore.Class(mailstore.ErrRejected))
	assert.Equal(t, "unavailable", mailstore.Class(errors.New("x")))
}
