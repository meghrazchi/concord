package porttest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func newShare(domain model.Domain, shared, grantee model.Mailbox, rights model.ShareRights, n int) model.MailboxShare {
	return model.MailboxShare{
		OrgID: domain.OrgID, DomainID: domain.ID, MailboxID: shared.ID, GranteeMailboxID: grantee.ID, Rights: rights, CreatedAt: at(n),
	}
}

// inboxMailboxShares checks the share methods of ports.InboxStore: granting,
// changing rights, listing from both sides, counting, deleting, the
// same-organization and same-domain rule, cascading deletes and isolation
// between organizations.
func inboxMailboxShares(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org, other := newOrg(t, stores), newOrg(t, stores)
	domain, otherDomainOfOrg := storedDNSDomain(ctx, t, stores, org.ID, 1), storedDNSDomain(ctx, t, stores, org.ID, 2)
	foreignDomain := storedDNSDomain(ctx, t, stores, other.ID, 3)
	team, ana, bob := newMailbox(t, domain, "team", 4), newMailbox(t, domain, "ana", 4), newMailbox(t, domain, "bob", 4)
	elsewhere, foreign := newMailbox(t, otherDomainOfOrg, "ana", 4), newMailbox(t, foreignDomain, "ana", 4)
	for _, m := range []*model.Mailbox{&team, &ana, &bob, &elsewhere} {
		require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, *m))
	}
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, other.ID, foreign))

	require.NoError(t, stores.Inbox.PutMailboxShare(ctx, org.ID, newShare(domain, team, ana, model.ShareRead, 5)))
	require.NoError(t, stores.Inbox.PutMailboxShare(ctx, org.ID, newShare(domain, team, bob, model.ShareReadWrite, 6)))

	shares, err := stores.Inbox.ListMailboxShares(ctx, org.ID, team.ID)
	require.NoError(t, err)
	require.Len(t, shares, 2)
	assert.Equal(t, ana.ID, shares[0].GranteeMailboxID, "oldest first")
	assert.Equal(t, model.ShareRead, shares[0].Rights)
	assert.Equal(t, domain.ID, shares[0].DomainID)
	assert.Equal(t, model.ShareReadWrite, shares[1].Rights)

	require.NoError(t, stores.Inbox.PutMailboxShare(ctx, org.ID, newShare(domain, team, ana, model.ShareReadWrite, 7)))
	shares, err = stores.Inbox.ListMailboxShares(ctx, org.ID, team.ID)
	require.NoError(t, err)
	require.Len(t, shares, 2, "a second grant of the pair changes it")
	for _, share := range shares {
		assert.Equal(t, model.ShareReadWrite, share.Rights)
	}

	granted, err := stores.Inbox.ListSharesGrantedTo(ctx, org.ID, ana.ID)
	require.NoError(t, err)
	require.Len(t, granted, 1)
	assert.Equal(t, team.ID, granted[0].MailboxID)
	none, err := stores.Inbox.ListSharesGrantedTo(ctx, org.ID, team.ID)
	require.NoError(t, err)
	assert.Empty(t, none, "being shared is not holding a grant")

	byMailbox, err := stores.Inbox.ListSharesOfMailboxes(ctx, org.ID, []model.MailboxID{team.ID, ana.ID})
	require.NoError(t, err)
	assert.Len(t, byMailbox[team.ID], 2)
	assert.Empty(t, byMailbox[ana.ID])

	n, err := stores.Inbox.CountMailboxShares(ctx, org.ID, team.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	n, err = stores.Inbox.CountSharesGrantedTo(ctx, org.ID, bob.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.NoError(t, stores.Inbox.LockMailboxShares(ctx, org.ID, team.ID))

	t.Run("refused", func(t *testing.T) {
		for name, share := range map[string]model.MailboxShare{
			"another domain of the organization": newShare(domain, team, elsewhere, model.ShareRead, 8),
			"another organization's mailbox":     newShare(domain, team, foreign, model.ShareRead, 8),
			"the domain of the other mailbox":    newShare(otherDomainOfOrg, team, ana, model.ShareRead, 8),
		} {
			require.ErrorIs(t, stores.Inbox.PutMailboxShare(ctx, org.ID, share), model.ErrNotFound, name)
		}
		self := newShare(domain, team, team, model.ShareRead, 8)
		require.ErrorIs(t, stores.Inbox.PutMailboxShare(ctx, org.ID, self), model.ErrInvalid, "a mailbox with itself")
		unknown := newShare(domain, team, ana, "owner", 8)
		require.ErrorIs(t, stores.Inbox.PutMailboxShare(ctx, org.ID, unknown), model.ErrInvalid, "rights outside the set")
		foreignShare := newShare(foreignDomain, foreign, foreign, model.ShareRead, 8)
		require.Error(t, stores.Inbox.PutMailboxShare(ctx, org.ID, foreignShare), "another tenant's share")
	})

	t.Run("isolation", func(t *testing.T) {
		seen, err := stores.Inbox.ListMailboxShares(ctx, other.ID, team.ID)
		require.NoError(t, err)
		assert.Empty(t, seen)
		seen, err = stores.Inbox.ListSharesGrantedTo(ctx, other.ID, ana.ID)
		require.NoError(t, err)
		assert.Empty(t, seen)
		require.ErrorIs(t, stores.Inbox.DeleteMailboxShare(ctx, other.ID, team.ID, ana.ID), model.ErrNotFound)
	})

	require.NoError(t, stores.Inbox.DeleteMailboxShare(ctx, org.ID, team.ID, ana.ID))
	require.ErrorIs(t, stores.Inbox.DeleteMailboxShare(ctx, org.ID, team.ID, ana.ID), model.ErrNotFound, "revoking twice")
	granted, err = stores.Inbox.ListSharesGrantedTo(ctx, org.ID, ana.ID)
	require.NoError(t, err)
	assert.Empty(t, granted)

	require.NoError(t, stores.Inbox.DeleteMailbox(ctx, org.ID, domain.ID, bob.ID))
	shares, err = stores.Inbox.ListMailboxShares(ctx, org.ID, team.ID)
	require.NoError(t, err)
	assert.Empty(t, shares, "deleting a grantee deletes its grants")
}
