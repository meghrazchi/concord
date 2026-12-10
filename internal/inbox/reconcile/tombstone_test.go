package reconcile_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/mailstore"
	"github.com/meghrazchi/concord/internal/inbox/reconcile"
	"github.com/meghrazchi/concord/internal/search/memory"
)

// deleteBo removes mbx_3 (bo@a.test, which has an app password) from the core.
func deleteBo(core *fakeSync) {
	core.mu.Lock()
	defer core.mu.Unlock()
	core.mailboxes["dom_a"] = core.mailboxes["dom_a"][:2]
}

func withAppPassword(core *fakeSync) {
	core.appPasswords["dom_a"] = map[string][]*corev1.AppPasswordHash{
		"mbx_3": {{Id: "apw_1", SecretHash: "$argon2id$v=19$m=1,t=1,p=1$c2FsdA$aGFzaA"}},
	}
}

func TestDeletedMailboxIsInertAtOnceWhileItsEraseKeepsFailing(t *testing.T) {
	t.Parallel()
	core := world()
	withAppPassword(core)
	eraser := &flakyEraser{index: memory.New()}
	eraser.failures.Store(100)
	harness := newEnv(t, core, reconcile.Options{Search: eraser, BackoffMin: time.Second})
	require.NoError(t, harness.r.Pass(t.Context()))
	bo := harness.get(t, mailstore.KindAccount, "bo@a.test")
	require.True(t, bo.Login)
	require.NotEmpty(t, bo.SecretsDigest)
	require.Equal(t, []string{"bo@a.test"}, bo.Emails)

	deleteBo(core)
	require.Error(t, harness.r.Pass(t.Context()), "the erase fails")

	tomb := harness.get(t, mailstore.KindAccount, "bo@a.test")
	assert.True(t, tomb.PendingErase)
	assert.False(t, tomb.Login, "no login over IMAP or POP3")
	assert.Empty(t, tomb.SecretsDigest, "no app password verifies any more")
	assert.Empty(t, tomb.Emails, "it receives nothing")
	assert.Equal(t, "mbx_3", tomb.Ref, "the reference and the organization stay: the erase needs them")
	assert.Equal(t, "org_1", tomb.OrgID)

	// The address is free for another principal while the erase is owed.
	require.NoError(t, harness.store.Create(t.Context(), mailstore.Principal{
		Kind: mailstore.KindList, Name: "concord-alias-als_9", Ref: "als_9", Emails: []string{"bo@a.test"},
	}))

	// Further failing passes leave the tombstone as it is.
	harness.clk.Advance(time.Hour)
	require.Error(t, harness.r.Pass(t.Context()))
	assert.True(t, harness.get(t, mailstore.KindAccount, "bo@a.test").PendingErase)
}

func TestTombstoneIsDeletedOnceTheEraseSucceeds(t *testing.T) {
	t.Parallel()
	core := world()
	withAppPassword(core)
	eraser := &flakyEraser{index: seededIndex(t)}
	eraser.failures.Store(1)
	harness := newEnv(t, core, reconcile.Options{Search: eraser, BackoffMin: time.Second})
	require.NoError(t, harness.r.Pass(t.Context()))
	deleteBo(core)
	require.Error(t, harness.r.Pass(t.Context()))
	assert.True(t, harness.get(t, mailstore.KindAccount, "bo@a.test").PendingErase)

	harness.clk.Advance(time.Minute)
	require.NoError(t, harness.r.Pass(t.Context()))
	_, exists := harness.store.Get(mailstore.KindAccount, "bo@a.test")
	assert.False(t, exists)
	assert.NotContains(t, indexed(t, eraser.index), "org_1/mbx_3")
}

func TestDeletedMailboxIsTombstonedThenDeletedWithSearchOff(t *testing.T) {
	t.Parallel()
	core := world()
	withAppPassword(core)
	harness := newEnv(t, core, reconcile.Options{})
	require.NoError(t, harness.r.Pass(t.Context()))
	calls := harness.store.Calls()
	deleteBo(core)
	require.NoError(t, harness.r.Pass(t.Context()))
	_, exists := harness.store.Get(mailstore.KindAccount, "bo@a.test")
	assert.False(t, exists)
	assert.Equal(t, calls+2, harness.store.Calls(), "one update (the tombstone) and one delete")
}

func TestDeletedMailboxIsRemovedFromItsAliasLists(t *testing.T) {
	t.Parallel()
	core := world()
	harness := newEnv(t, core, reconcile.Options{Search: &flakyEraser{index: memory.New()}, BackoffMin: time.Second})
	require.NoError(t, harness.r.Pass(t.Context()))
	require.Equal(t, []string{"ana@a.test"}, harness.get(t, mailstore.KindList, "concord-alias-als_1").Members)

	core.mu.Lock()
	core.mailboxes["dom_a"] = core.mailboxes["dom_a"][1:] // ana (mbx_1) is deleted
	core.mu.Unlock()
	require.NoError(t, harness.r.Pass(t.Context()))
	assert.Empty(t, harness.get(t, mailstore.KindList, "concord-alias-als_1").Members, "no list delivers to the deleted mailbox")
	_, exists := harness.store.Get(mailstore.KindAccount, "ana@a.test")
	assert.False(t, exists)
}

func TestTombstoningStaysWithinTheDeleteLimit(t *testing.T) {
	t.Parallel()
	core := world()
	eraser := &flakyEraser{index: memory.New()}
	harness := newEnv(t, core, reconcile.Options{Search: eraser, MaxDeletes: 1})
	require.NoError(t, harness.r.Pass(t.Context()))
	core.mu.Lock()
	core.mailboxes["dom_a"] = nil
	core.mu.Unlock()

	require.Error(t, harness.r.Pass(t.Context()), "one mailbox is removed per pass, the rest wait")
	gone, tombstoned := 0, 0
	for _, name := range []string{"ana@a.test", "old@a.test", "bo@a.test"} {
		account, exists := harness.store.Get(mailstore.KindAccount, name)
		switch {
		case !exists:
			gone++
		case account.PendingErase:
			tombstoned++
		}
	}
	assert.Equal(t, 1, gone, "one account was tombstoned and deleted")
	assert.Zero(t, tombstoned)
	untouched := 0
	for _, name := range []string{"ana@a.test", "old@a.test", "bo@a.test"} {
		if account, exists := harness.store.Get(mailstore.KindAccount, name); exists && !account.PendingErase {
			untouched++
		}
	}
	assert.Equal(t, 2, untouched, "the others keep their login until their turn")
	require.Error(t, harness.r.Pass(t.Context()))
	require.NoError(t, harness.r.Pass(t.Context()), "the last one fits in the limit")
}
