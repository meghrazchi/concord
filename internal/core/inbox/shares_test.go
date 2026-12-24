package inbox_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// sharesFixture has inbound mail enabled on domA with the mailboxes
// team@acme.example (to be shared), ana@ and bob@, and on domB with
// carol@globex.example.
type sharesFixture struct {
	*fixture
	team, ana, bob, carol inbox.MailboxView
}

func newSharesFixture(t *testing.T) *sharesFixture {
	t.Helper()
	env := newFixture(t)
	env.enable(env.adminA, env.domA)
	env.enable(env.adminA, env.domA2)
	env.enable(env.adminB, env.domB)
	return &sharesFixture{
		fixture: env,
		team:    env.mailbox(env.adminA, env.domA, "team"), ana: env.mailbox(env.adminA, env.domA, "ana"),
		bob: env.mailbox(env.adminA, env.domA, "bob"), carol: env.mailbox(env.adminB, env.domB, "carol"),
	}
}

func (env *sharesFixture) put(p model.Principal, domain model.Domain, shared, grantee inbox.MailboxView, rights string) (model.MailboxShare, error) {
	return env.svc.PutMailboxShare(env.t.Context(), p, inbox.PutMailboxShareInput{
		DomainID: string(domain.ID), MailboxID: string(shared.ID), GranteeMailboxID: string(grantee.ID), Rights: rights,
	})
}

func (env *sharesFixture) mailboxPrincipal(m inbox.MailboxView) model.Principal {
	return model.Principal{OrgID: env.orgA, Kind: model.CredentialMailbox, MailboxID: m.ID, MailboxAddress: m.Address}
}

func TestPutMailboxShareGrantsAndChangesRights(t *testing.T) {
	t.Parallel()
	env := newSharesFixture(t)

	share, err := env.put(env.adminA, env.domA, env.team, env.ana, "read")
	require.NoError(t, err)
	assert.Equal(t, env.team.ID, share.MailboxID)
	assert.Equal(t, env.ana.ID, share.GranteeMailboxID)
	assert.Equal(t, model.ShareRead, share.Rights)

	_, err = env.put(env.adminA, env.domA, env.team, env.ana, "read_write")
	require.NoError(t, err)
	shares, err := env.svc.ListMailboxShares(t.Context(), env.adminA, string(env.domA.ID), string(env.team.ID))
	require.NoError(t, err)
	require.Len(t, shares, 1, "a second grant of the pair changes it")
	assert.Equal(t, model.ShareReadWrite, shares[0].Rights)
}

func TestPutMailboxShareAuditsChangesOnly(t *testing.T) {
	t.Parallel()
	env := newSharesFixture(t)
	count := func() int {
		events, err := env.mem.Stores().Audit.ListAudit(t.Context(), env.orgA, model.AuditFilter{}, model.PageRequest{Size: 100})
		require.NoError(t, err)
		n := 0
		for _, e := range events.Items {
			if e.Action == inbox.ActionMailboxShareGrant {
				n++
			}
		}
		return n
	}
	_, err := env.put(env.adminA, env.domA, env.team, env.ana, "read")
	require.NoError(t, err)
	_, err = env.put(env.adminA, env.domA, env.team, env.ana, "read")
	require.NoError(t, err)
	assert.Equal(t, 1, count(), "the same grant again is not audited twice")
	_, err = env.put(env.adminA, env.domA, env.team, env.ana, "read_write")
	require.NoError(t, err)
	assert.Equal(t, 2, count(), "a change is audited")
}

func TestPutMailboxShareStaysInOrganizationAndDomain(t *testing.T) {
	t.Parallel()
	env := newSharesFixture(t)
	other := env.mailbox(env.adminA, env.domA2, "ana")

	cases := map[string]struct {
		principal model.Principal
		domain    model.Domain
		shared    inbox.MailboxView
		grantee   inbox.MailboxView
	}{
		"grantee of another organization": {env.adminA, env.domA, env.team, env.carol},
		"shared mailbox of another org":   {env.adminA, env.domA, env.carol, env.ana},
		"grantee of another domain":       {env.adminA, env.domA, env.team, other},
		"shared mailbox of another dom":   {env.adminA, env.domA, other, env.ana},
		"another org's admin, our boxes":  {env.adminB, env.domA, env.team, env.ana},
		"another org's admin, its domain": {env.adminB, env.domB, env.team, env.ana},
	}
	for name, c := range cases {
		_, err := env.put(c.principal, c.domain, c.shared, c.grantee, "read")
		require.ErrorIs(t, err, model.ErrNotFound, name)
	}
	for _, m := range []inbox.MailboxView{env.team, env.ana, env.carol, other} {
		access, err := env.svc.SharedAccessOf(t.Context(), model.Principal{OrgID: m.OrgID, Kind: model.CredentialMailbox, MailboxID: m.ID})
		require.NoError(t, err)
		assert.Empty(t, access, "nothing was granted")
	}
}

func TestPutMailboxShareValidates(t *testing.T) {
	t.Parallel()
	env := newSharesFixture(t)
	ctx := t.Context()
	for name, rights := range map[string]string{"empty": "", "unknown": "owner", "send as": "send_as", "case": "READ"} {
		_, err := env.put(env.adminA, env.domA, env.team, env.ana, rights)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
	_, err := env.put(env.adminA, env.domA, env.team, env.team, "read")
	require.ErrorIs(t, err, model.ErrInvalid, "a mailbox with itself")
	_, err = env.svc.PutMailboxShare(ctx, env.adminA, inbox.PutMailboxShareInput{DomainID: string(env.domA.ID), MailboxID: "nope", GranteeMailboxID: string(env.ana.ID), Rights: "read"})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestMailboxShareScopes(t *testing.T) {
	t.Parallel()
	env := newSharesFixture(t)
	readOnly := env.adminA
	readOnly.Scopes = []model.Scope{model.ScopeInboxRead}
	writeOnly := env.adminA
	writeOnly.Scopes = []model.Scope{model.ScopeInboxWrite}

	_, err := env.put(readOnly, env.domA, env.team, env.ana, "read")
	require.ErrorIs(t, err, model.ErrPermissionDenied, "granting needs inbox:write")
	_, err = env.put(writeOnly, env.domA, env.team, env.ana, "read")
	require.NoError(t, err)
	_, err = env.svc.ListMailboxShares(t.Context(), writeOnly, string(env.domA.ID), string(env.team.ID))
	require.ErrorIs(t, err, model.ErrPermissionDenied, "listing needs inbox:read")
	_, err = env.svc.ListMailboxShares(t.Context(), readOnly, string(env.domA.ID), string(env.team.ID))
	require.NoError(t, err)
	require.ErrorIs(t, env.svc.DeleteMailboxShare(t.Context(), readOnly, string(env.domA.ID), string(env.team.ID), string(env.ana.ID)), model.ErrPermissionDenied)

	mailbox := env.mailboxPrincipal(env.team)
	_, err = env.put(mailbox, env.domA, env.team, env.bob, "read")
	require.ErrorIs(t, err, model.ErrPermissionDenied, "a mailbox cannot share itself: it holds no inbox scope")
	domainBound := env.adminA
	domainBound.DomainID = env.domA2.ID
	_, err = env.put(domainBound, env.domA, env.team, env.bob, "read")
	require.ErrorIs(t, err, model.ErrNotFound, "a key bound to another domain")
}

func TestDeleteMailboxShare(t *testing.T) {
	t.Parallel()
	env := newSharesFixture(t)
	ctx := t.Context()
	_, err := env.put(env.adminA, env.domA, env.team, env.ana, "read")
	require.NoError(t, err)

	require.ErrorIs(t, env.svc.DeleteMailboxShare(ctx, env.adminB, string(env.domA.ID), string(env.team.ID), string(env.ana.ID)), model.ErrNotFound,
		"another organization cannot revoke it")
	require.NoError(t, env.svc.DeleteMailboxShare(ctx, env.adminA, string(env.domA.ID), string(env.team.ID), string(env.ana.ID)))
	require.ErrorIs(t, env.svc.DeleteMailboxShare(ctx, env.adminA, string(env.domA.ID), string(env.team.ID), string(env.ana.ID)), model.ErrNotFound, "revoking twice")

	access, err := env.svc.SharedAccessOf(ctx, env.mailboxPrincipal(env.ana))
	require.NoError(t, err)
	assert.Empty(t, access, "a revoked grant is gone from the answer the proxy gets")
}

func TestSharedAccessOf(t *testing.T) {
	t.Parallel()
	env := newSharesFixture(t)
	ctx := t.Context()
	sales := env.mailbox(env.adminA, env.domA, "sales")
	_, err := env.put(env.adminA, env.domA, env.team, env.ana, "read")
	require.NoError(t, err)
	_, err = env.put(env.adminA, env.domA, sales, env.ana, "read_write")
	require.NoError(t, err)

	access, err := env.svc.SharedAccessOf(ctx, env.mailboxPrincipal(env.ana))
	require.NoError(t, err)
	assert.ElementsMatch(t, []inbox.SharedAccess{
		{Address: "team@acme.example", Rights: model.ShareRead},
		{Address: "sales@acme.example", Rights: model.ShareReadWrite},
	}, access)

	bobAccess, err := env.svc.SharedAccessOf(ctx, env.mailboxPrincipal(env.bob))
	require.NoError(t, err)
	assert.Empty(t, bobAccess, "a grant is not transitive and not for everyone")
	teamAccess, err := env.svc.SharedAccessOf(ctx, env.mailboxPrincipal(env.team))
	require.NoError(t, err)
	assert.Empty(t, teamAccess, "being shared is not holding access")

	for name, p := range map[string]model.Principal{
		"an API key":         env.adminA,
		"no mailbox":         {OrgID: env.orgA, Kind: model.CredentialMailbox},
		"no organization":    {Kind: model.CredentialMailbox, MailboxID: env.ana.ID},
		"another org's ana":  {OrgID: env.orgB, Kind: model.CredentialMailbox, MailboxID: env.ana.ID},
		"unknown mailbox ID": {OrgID: env.orgA, Kind: model.CredentialMailbox, MailboxID: "mbx_00000000000000000000000000"},
	} {
		got, err := env.svc.SharedAccessOf(ctx, p)
		require.NoError(t, err, name)
		assert.Empty(t, got, name)
	}
}

func TestSharedAccessOmitsInactiveSharedMailboxes(t *testing.T) {
	t.Parallel()
	env := newSharesFixture(t)
	ctx := t.Context()
	_, err := env.put(env.adminA, env.domA, env.team, env.ana, "read")
	require.NoError(t, err)

	off := false
	_, err = env.svc.UpdateMailbox(ctx, env.adminA, inbox.UpdateMailboxInput{
		DomainID: string(env.domA.ID), MailboxID: string(env.team.ID), Active: &off, IdempotencyKey: key(),
	})
	require.NoError(t, err)
	access, err := env.svc.SharedAccessOf(ctx, env.mailboxPrincipal(env.ana))
	require.NoError(t, err)
	assert.Empty(t, access, "a deactivated mailbox is not opened")
}

func TestDeletingAMailboxEndsItsShares(t *testing.T) {
	t.Parallel()
	env := newSharesFixture(t)
	ctx := t.Context()
	_, err := env.put(env.adminA, env.domA, env.team, env.ana, "read")
	require.NoError(t, err)
	require.NoError(t, env.svc.DeleteMailbox(ctx, env.adminA, string(env.domA.ID), string(env.team.ID), key()))

	access, err := env.svc.SharedAccessOf(ctx, env.mailboxPrincipal(env.ana))
	require.NoError(t, err)
	assert.Empty(t, access)
}

func TestMailboxShareLimits(t *testing.T) {
	t.Parallel()
	env := newSharesFixture(t)
	ctx := t.Context()
	grantees := make([]inbox.MailboxView, 0, model.MaxSharesPerMailbox+1)
	for i := range model.MaxSharesPerMailbox + 1 {
		grantees = append(grantees, env.mailbox(env.adminA, env.domA, fmt.Sprintf("user%02d", i)))
	}
	for _, grantee := range grantees[:model.MaxSharesPerMailbox] {
		_, err := env.put(env.adminA, env.domA, env.team, grantee, "read")
		require.NoError(t, err)
	}
	_, err := env.put(env.adminA, env.domA, env.team, grantees[model.MaxSharesPerMailbox], "read")
	require.Equal(t, reason.QuotaExceeded, reasonOf(err), "a mailbox is shared with at most 50")
	_, err = env.put(env.adminA, env.domA, env.team, grantees[0], "read_write")
	require.NoError(t, err, "changing an existing grant is not a new one")

	// A mailbox holds at most 50 grants.
	greedy := env.mailbox(env.adminA, env.domA, "greedy")
	for i := range model.MaxSharesPerGrantee {
		shared := env.mailbox(env.adminA, env.domA, fmt.Sprintf("shared%02d", i))
		_, err := env.put(env.adminA, env.domA, shared, greedy, "read")
		require.NoError(t, err)
	}
	extra := env.mailbox(env.adminA, env.domA, "extra")
	_, err = env.put(env.adminA, env.domA, extra, greedy, "read")
	require.Equal(t, reason.QuotaExceeded, reasonOf(err))
	_, err = env.svc.SharedAccessOf(ctx, env.mailboxPrincipal(greedy))
	require.NoError(t, err)
}

func TestListSharesOfMailboxesForTheReconciler(t *testing.T) {
	t.Parallel()
	env := newSharesFixture(t)
	ctx := t.Context()
	_, err := env.put(env.adminA, env.domA, env.team, env.ana, "read")
	require.NoError(t, err)

	byMailbox, err := env.svc.ListSharesOfMailboxes(ctx, string(env.orgA), []model.MailboxID{env.team.ID, env.bob.ID})
	require.NoError(t, err)
	require.Len(t, byMailbox[env.team.ID], 1)
	assert.Empty(t, byMailbox[env.bob.ID])

	foreign, err := env.svc.ListSharesOfMailboxes(ctx, string(env.orgB), []model.MailboxID{env.team.ID})
	require.NoError(t, err)
	assert.Empty(t, foreign, "another organization's read finds nothing")

	_, err = env.svc.ListSharesOfMailboxes(ctx, "org_nope", nil)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = env.svc.ListSharesOfMailboxes(ctx, string(env.orgA), make([]model.MailboxID, 1001))
	require.ErrorIs(t, err, model.ErrInvalid)
}

// downStore fails every share read, like an unreachable database.
func TestSharedAccessStoreDownIsUnavailable(t *testing.T) {
	t.Parallel()
	env := newSharesFixture(t)
	deps := env.deps
	deps.Inbox = failingShares{deps.Inbox}
	svc, err := inbox.New(deps)
	require.NoError(t, err)
	_, err = svc.SharedAccessOf(t.Context(), env.mailboxPrincipal(env.ana))
	require.ErrorIs(t, err, model.ErrUnavailable, "the proxy must not treat a failure as no access and must not open anything")
}

type failingShares struct {
	ports.InboxStore
}

func (failingShares) ListSharesGrantedTo(context.Context, model.OrgID, model.MailboxID) ([]model.MailboxShare, error) {
	return nil, model.ErrUnavailable
}
