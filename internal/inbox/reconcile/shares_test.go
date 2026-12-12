package reconcile_test

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/mailstore"
	"github.com/meghrazchi/concord/internal/inbox/reconcile"
)

// setSharesOfFirstMailbox sets the grants of mbx_1 in dom_a.
func (f *fakeSync) setSharesOfFirstMailbox(grants ...*corev1.MailboxShareGrant) {
	f.mu.Lock()
	defer f.mu.Unlock()
	const domainID = "dom_a"
	if f.shares[domainID] == nil {
		f.shares[domainID] = map[string][]*corev1.MailboxShareGrant{}
	}
	f.shares[domainID]["mbx_1"] = grants
}

func grant(granteeMailboxID string, rights corev1.MailboxShareRights) *corev1.MailboxShareGrant {
	return &corev1.MailboxShareGrant{GranteeMailboxId: granteeMailboxID, Rights: rights}
}

const (
	readRights  = corev1.MailboxShareRights_MAILBOX_SHARE_RIGHTS_READ
	writeRights = corev1.MailboxShareRights_MAILBOX_SHARE_RIGHTS_READ_WRITE
)

type sharesEnv struct {
	*env
	sharer *mailstore.MemorySharer
}

// newSharesEnv is world(): mbx_1 is ana@a.test, mbx_3 bo@a.test and mbx_2
// old@a.test, which is inactive.
func newSharesEnv(t *testing.T, syncServer *fakeSync) *sharesEnv {
	t.Helper()
	sharer := mailstore.NewMemorySharer()
	return &sharesEnv{env: newEnv(t, syncServer, reconcile.Options{Sharer: sharer, ShareRefresh: time.Hour}), sharer: sharer}
}

func TestSharesAreAppliedToTheSharedAccount(t *testing.T) {
	t.Parallel()
	syncServer := world()
	syncServer.setSharesOfFirstMailbox(grant("mbx_3", readRights))
	env := newSharesEnv(t, syncServer)
	require.NoError(t, env.r.Pass(t.Context()))

	assert.Equal(t, []mailstore.Share{{Grantee: "bo@a.test"}}, env.sharer.Applied("ana@a.test"))
	assert.Equal(t, []string{"ana@a.test"}, env.sharer.Owners(), "only the shared mailbox has access applied")
	assert.NotEmpty(t, env.get(t, mailstore.KindAccount, "ana@a.test").SharesDigest, "recorded once applied")
	assert.Empty(t, env.get(t, mailstore.KindAccount, "bo@a.test").SharesDigest)

	calls, applies := env.store.Calls(), env.sharer.Calls()
	require.NoError(t, env.r.Pass(t.Context()))
	assert.Equal(t, calls, env.store.Calls(), "a converged pass writes nothing")
	assert.Equal(t, applies, env.sharer.Calls(), "and applies nothing")
}

func TestShareRightsAndGranteesAreMapped(t *testing.T) {
	t.Parallel()
	syncServer := world()
	syncServer.setSharesOfFirstMailbox(
		grant("mbx_3", writeRights),
		grant("mbx_2", readRights),    // inactive: cannot log in
		grant("mbx_gone", readRights), // not a mailbox of the domain
		grant("mbx_3", readRights),    // the same grantee twice: the wider right stays
		grant("mbx_1", readRights),    // itself
		grant("mbx_3", corev1.MailboxShareRights_MAILBOX_SHARE_RIGHTS_UNSPECIFIED))
	env := newSharesEnv(t, syncServer)
	require.NoError(t, env.r.Pass(t.Context()))

	applied := env.sharer.Applied("ana@a.test")
	assert.Contains(t, applied, mailstore.Share{Grantee: "bo@a.test", Write: true})
	assert.NotContains(t, applied, mailstore.Share{Grantee: "old@a.test"}, "an inactive grantee is left out")
	assert.NotContains(t, applied, mailstore.Share{Grantee: "bo@a.test"}, "one entry per grantee")
	for _, share := range applied {
		assert.NotEqual(t, "mbx_gone", share.Grantee)
	}
}

func TestChangingAndRevokingSharesReachesTheServer(t *testing.T) {
	t.Parallel()
	syncServer := world()
	syncServer.setSharesOfFirstMailbox(grant("mbx_3", readRights))
	env := newSharesEnv(t, syncServer)
	require.NoError(t, env.r.Pass(t.Context()))

	syncServer.setSharesOfFirstMailbox(grant("mbx_3", writeRights))
	require.NoError(t, env.r.Pass(t.Context()))
	assert.Equal(t, []mailstore.Share{{Grantee: "bo@a.test", Write: true}}, env.sharer.Applied("ana@a.test"))

	syncServer.setSharesOfFirstMailbox()
	require.NoError(t, env.r.Pass(t.Context()))
	assert.Empty(t, env.sharer.Applied("ana@a.test"), "revoking removes the access")
	assert.Empty(t, env.get(t, mailstore.KindAccount, "ana@a.test").SharesDigest)
}

func TestDeactivatingTheSharedMailboxEndsItsShares(t *testing.T) {
	t.Parallel()
	syncServer := world()
	syncServer.setSharesOfFirstMailbox(grant("mbx_3", readRights))
	env := newSharesEnv(t, syncServer)
	require.NoError(t, env.r.Pass(t.Context()))
	require.NotEmpty(t, env.sharer.Applied("ana@a.test"))

	syncServer.mu.Lock()
	syncServer.mailboxes["dom_a"][0].Active = false
	syncServer.mu.Unlock()
	require.NoError(t, env.r.Pass(t.Context()))
	assert.Empty(t, env.sharer.Applied("ana@a.test"))
}

func TestFailedShareApplyIsRetriedAndNotRecorded(t *testing.T) {
	t.Parallel()
	syncServer := world()
	syncServer.setSharesOfFirstMailbox(grant("mbx_3", readRights))
	env := newSharesEnv(t, syncServer)
	down := true
	env.sharer.Fail = func(string) error {
		if down {
			return mailstore.ErrUnavailable
		}
		return nil
	}
	require.Error(t, env.r.Pass(t.Context()))
	assert.Empty(t, env.get(t, mailstore.KindAccount, "ana@a.test").SharesDigest, "a failed apply records nothing")
	assert.Empty(t, env.sharer.Applied("ana@a.test"))

	down = false
	env.clk.Advance(time.Hour) // past the item's backoff
	require.NoError(t, env.r.Pass(t.Context()))
	assert.NotEmpty(t, env.get(t, mailstore.KindAccount, "ana@a.test").SharesDigest)
	assert.Len(t, env.sharer.Applied("ana@a.test"), 1)
}

func TestSharesAreAppliedAgainAfterTheRefreshInterval(t *testing.T) {
	t.Parallel()
	syncServer := world()
	syncServer.setSharesOfFirstMailbox(grant("mbx_3", readRights))
	env := newSharesEnv(t, syncServer)
	require.NoError(t, env.r.Pass(t.Context()))
	applies := env.sharer.Calls()

	env.clk.Advance(30 * time.Minute)
	require.NoError(t, env.r.Pass(t.Context()))
	assert.Equal(t, applies, env.sharer.Calls())
	env.clk.Advance(31 * time.Minute)
	require.NoError(t, env.r.Pass(t.Context()))
	assert.Equal(t, applies+1, env.sharer.Calls(), "folders created since are shared too")
}

func TestWithoutASharerGrantsAreIgnored(t *testing.T) {
	t.Parallel()
	syncServer := world()
	syncServer.setSharesOfFirstMailbox(grant("mbx_3", readRights))
	env := newEnv(t, syncServer, reconcile.Options{})
	require.NoError(t, env.r.Pass(t.Context()))
	assert.Empty(t, env.get(t, mailstore.KindAccount, "ana@a.test").SharesDigest)

	calls := env.store.Calls()
	require.NoError(t, env.r.Pass(t.Context()))
	assert.Equal(t, calls, env.store.Calls(), "no endless updates for a digest nobody records")
}

func TestShareReadFailureAppliesNothing(t *testing.T) {
	t.Parallel()
	syncServer := world()
	syncServer.setSharesOfFirstMailbox(grant("mbx_3", readRights))
	env := newSharesEnv(t, syncServer)
	require.NoError(t, env.r.Pass(t.Context()))
	applies := env.sharer.Calls()

	syncServer.setSharesOfFirstMailbox()
	syncServer.failOn["mailboxes:dom_a"] = errors.New("core down")
	require.Error(t, env.r.Pass(t.Context()))
	assert.Equal(t, applies, env.sharer.Calls(), "a partial read never revokes access")
	assert.NotEmpty(t, env.sharer.Applied("ana@a.test"))
}
