// Package mailstoretest is the contract suite every mailstore.Store driver
// passes.
package mailstoretest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/mailstore"
)

// Harness builds a fresh, empty driver and a way to add a principal
// Concord does not manage.
type Harness func(t *testing.T) (store mailstore.Store, addUnmanaged func(p mailstore.Principal))

// Lifecycle runs the create, list, update and delete case alone.
func Lifecycle(t *testing.T, h Harness) { t.Helper(); lifecycle(t, h) }

// Conflicts runs the address and name conflict case alone.
func Conflicts(t *testing.T, h Harness) { t.Helper(); conflicts(t, h) }

// Run runs the suite.
func Run(t *testing.T, h Harness) {
	t.Helper()
	t.Run("lifecycle", func(t *testing.T) { t.Parallel(); lifecycle(t, h) })
	t.Run("conflicts", func(t *testing.T) { t.Parallel(); conflicts(t, h) })
	t.Run("unmanaged invisible", func(t *testing.T) { t.Parallel(); unmanaged(t, h) })
}

func lifecycle(t *testing.T, h Harness) {
	t.Helper()
	s, _ := h(t)
	ctx := t.Context()
	dom := mailstore.Principal{Kind: mailstore.KindDomain, Name: "Example.com", Ref: "dom_1"}
	acct := mailstore.Principal{
		Kind: mailstore.KindAccount, Name: "ana@example.com", Ref: "mbx_1",
		Emails: []string{"ana@example.com"}, QuotaBytes: 1 << 30, Login: true,
	}
	list := mailstore.Principal{
		Kind: mailstore.KindList, Name: "concord-alias-als_1", Ref: "als_1",
		Emails: []string{"sales@example.com", "@example.com"}, Members: []string{"ana@example.com"},
	}
	for _, p := range []mailstore.Principal{dom, acct, list} {
		require.NoError(t, s.Create(ctx, p))
	}
	got, err := s.List(ctx)
	require.NoError(t, err)
	require.Len(t, got, 3)
	byKey := map[mailstore.Key]mailstore.Principal{}
	for _, p := range got {
		byKey[p.Key()] = p
	}
	for _, want := range []mailstore.Principal{dom, acct, list} {
		want.Normalize()
		have, ok := byKey[want.Key()]
		require.True(t, ok, want.Name)
		assert.True(t, want.Equal(&have), "%+v != %+v", want, have)
	}

	acct.QuotaBytes, acct.Login, acct.Emails = 2<<30, false, nil
	require.NoError(t, s.Update(ctx, acct))
	list.Members = []string{}
	require.NoError(t, s.Update(ctx, list))
	got, err = s.List(ctx)
	require.NoError(t, err)
	for _, p := range got {
		switch p.Kind {
		case mailstore.KindAccount:
			assert.Equal(t, int64(2<<30), p.QuotaBytes)
			assert.False(t, p.Login)
			assert.Empty(t, p.Emails)
		case mailstore.KindList:
			assert.Empty(t, p.Members)
		case mailstore.KindDomain:
		}
	}

	require.NoError(t, s.Delete(ctx, mailstore.KindList, list.Name))
	require.NoError(t, s.Delete(ctx, mailstore.KindAccount, acct.Name))
	require.NoError(t, s.Delete(ctx, mailstore.KindDomain, "example.com"))
	require.ErrorIs(t, s.Delete(ctx, mailstore.KindDomain, "example.com"), mailstore.ErrNotFound)
	require.ErrorIs(t, s.Update(ctx, acct), mailstore.ErrNotFound)
	got, err = s.List(ctx)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func conflicts(t *testing.T, h Harness) {
	t.Helper()
	s, _ := h(t)
	ctx := t.Context()
	a := mailstore.Principal{Kind: mailstore.KindAccount, Name: "a@x.test", Ref: "mbx_a", Emails: []string{"a@x.test"}, QuotaBytes: 1 << 20}
	require.NoError(t, s.Create(ctx, a))
	require.ErrorIs(t, s.Create(ctx, a), mailstore.ErrConflict)
	b := mailstore.Principal{Kind: mailstore.KindAccount, Name: "b@x.test", Ref: "mbx_b", Emails: []string{"a@x.test"}, QuotaBytes: 1 << 20}
	require.ErrorIs(t, s.Create(ctx, b), mailstore.ErrConflict)
	b.Emails = []string{"b@x.test"}
	require.NoError(t, s.Create(ctx, b))
	b.Emails = []string{"a@x.test"}
	require.ErrorIs(t, s.Update(ctx, b), mailstore.ErrConflict)
	require.Error(t, s.Create(ctx, mailstore.Principal{Kind: "bogus", Name: "x"}))
}

func unmanaged(t *testing.T, h Harness) {
	t.Helper()
	s, add := h(t)
	ctx := t.Context()
	add(mailstore.Principal{Kind: mailstore.KindAccount, Name: "admin", Emails: []string{"postmaster@x.test"}})
	got, err := s.List(ctx)
	require.NoError(t, err)
	assert.Empty(t, got)
	c := mailstore.Principal{Kind: mailstore.KindAccount, Name: "admin", Ref: "mbx_c", QuotaBytes: 1 << 20}
	require.ErrorIs(t, s.Create(ctx, c), mailstore.ErrConflict)
	c = mailstore.Principal{Kind: mailstore.KindAccount, Name: "p@x.test", Ref: "mbx_c", Emails: []string{"postmaster@x.test"}, QuotaBytes: 1 << 20}
	require.ErrorIs(t, s.Create(ctx, c), mailstore.ErrConflict)
}
