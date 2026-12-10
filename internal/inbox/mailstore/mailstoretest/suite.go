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
func Lifecycle(t *testing.T, h Harness) { t.Helper(); runLifecycle(t, h) }

// Conflicts runs the address and name conflict case alone.
func Conflicts(t *testing.T, h Harness) { t.Helper(); runConflicts(t, h) }

// Run runs the suite.
func Run(t *testing.T, h Harness) {
	t.Helper()
	t.Run("lifecycle", func(t *testing.T) { t.Parallel(); runLifecycle(t, h) })
	t.Run("conflicts", func(t *testing.T) { t.Parallel(); runConflicts(t, h) })
	t.Run("secrets", func(t *testing.T) { t.Parallel(); runSecrets(t, h) })
	t.Run("unmanaged invisible", func(t *testing.T) { t.Parallel(); unmanaged(t, h) })
}

func runLifecycle(t *testing.T, h Harness) {
	t.Helper()
	store, _ := h(t)
	ctx := t.Context()
	dom := mailstore.Principal{Kind: mailstore.KindDomain, Name: "Example.com", Ref: "dom_1"}
	acct := mailstore.Principal{
		Kind: mailstore.KindAccount, Name: "ana@example.com", Ref: "mbx_1", OrgID: "org_1",
		Emails: []string{"ana@example.com"}, QuotaBytes: 1 << 30, Login: true,
	}
	list := mailstore.Principal{
		Kind: mailstore.KindList, Name: "concord-alias-als_1", Ref: "als_1",
		Emails: []string{"sales@example.com", "@example.com"}, Members: []string{"ana@example.com"},
	}
	wanted := []mailstore.Principal{dom, acct, list}
	for i := range wanted {
		require.NoError(t, store.Create(ctx, wanted[i]))
	}
	got, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, got, 3)
	byKey := map[mailstore.Key]mailstore.Principal{}
	for i := range got {
		byKey[got[i].Key()] = got[i]
	}
	for i := range wanted {
		want := wanted[i]
		want.Normalize()
		have, ok := byKey[want.Key()]
		require.True(t, ok, want.Name)
		assert.True(t, want.Equal(&have), "%+v != %+v", want, have)
	}

	acct.QuotaBytes, acct.Login, acct.Emails = 2<<30, false, nil
	require.NoError(t, store.Update(ctx, acct))
	list.Members = []string{}
	require.NoError(t, store.Update(ctx, list))
	got, err = store.List(ctx)
	require.NoError(t, err)
	for i := range got {
		p := &got[i]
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

	require.NoError(t, store.Delete(ctx, mailstore.KindList, list.Name))
	require.NoError(t, store.Delete(ctx, mailstore.KindAccount, acct.Name))
	require.NoError(t, store.Delete(ctx, mailstore.KindDomain, "example.com"))
	require.ErrorIs(t, store.Delete(ctx, mailstore.KindDomain, "example.com"), mailstore.ErrNotFound)
	require.ErrorIs(t, store.Update(ctx, acct), mailstore.ErrNotFound)
	got, err = store.List(ctx)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func runConflicts(t *testing.T, h Harness) {
	t.Helper()
	store, _ := h(t)
	ctx := t.Context()
	a := mailstore.Principal{Kind: mailstore.KindAccount, Name: "a@x.test", Ref: "mbx_a", Emails: []string{"a@x.test"}, QuotaBytes: 1 << 20}
	require.NoError(t, store.Create(ctx, a))
	require.ErrorIs(t, store.Create(ctx, a), mailstore.ErrConflict)
	b := mailstore.Principal{Kind: mailstore.KindAccount, Name: "b@x.test", Ref: "mbx_b", Emails: []string{"a@x.test"}, QuotaBytes: 1 << 20}
	require.ErrorIs(t, store.Create(ctx, b), mailstore.ErrConflict)
	b.Emails = []string{"b@x.test"}
	require.NoError(t, store.Create(ctx, b))
	b.Emails = []string{"a@x.test"}
	require.ErrorIs(t, store.Update(ctx, b), mailstore.ErrConflict)
	require.Error(t, store.Create(ctx, mailstore.Principal{Kind: "bogus", Name: "x"}))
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
