package porttest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

const testArgonHash = "$argon2id$v=19$m=19456,t=2,p=1$c29tZXNhbHRzb21lc2FsdA$aGFzaGhhc2hoYXNoaGFzaGhhc2hoYXNoaGFzaGhhc2g"

func newAppPassword(t *testing.T, m model.Mailbox, keyID string, n int) model.AppPassword {
	t.Helper()
	return model.AppPassword{
		ID: model.NewAppPasswordID(newUUID(t)), OrgID: m.OrgID, MailboxID: m.ID, Label: "Phone " + keyID,
		KeyID: keyID, SecretHash: testArgonHash, CreatedAt: at(n),
	}
}

// inboxAppPasswords checks the app password methods of ports.InboxStore:
// creation, lookups, listing, revoking, touching, the active hashes and
// isolation between organizations.
func inboxAppPasswords(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org, other := newOrg(t, stores), newOrg(t, stores)
	domain := storedDNSDomain(ctx, t, stores, org.ID, 1)
	ana, bob := newMailbox(t, domain, "ana", 2), newMailbox(t, domain, "bob", 2)
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, ana))
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, bob))

	phone, laptop := newAppPassword(t, ana, "aaaaaaaa", 3), newAppPassword(t, ana, "bbbbbbbb", 4)
	other1 := newAppPassword(t, bob, "cccccccc", 5)
	for _, apw := range []*model.AppPassword{&phone, &laptop, &other1} {
		require.NoError(t, stores.Inbox.CreateAppPassword(ctx, org.ID, *apw))
	}

	got, err := stores.Inbox.GetAppPassword(ctx, org.ID, ana.ID, phone.ID)
	require.NoError(t, err)
	assert.Equal(t, phone.ID, got.ID)
	assert.Equal(t, org.ID, got.OrgID)
	assert.Equal(t, ana.ID, got.MailboxID)
	assert.Equal(t, phone.Label, got.Label)
	assert.Equal(t, "aaaaaaaa", got.KeyID)
	assert.Equal(t, testArgonHash, got.SecretHash)
	sameTime(t, at(3), got.CreatedAt)
	assert.True(t, got.LastUsedAt.IsZero())
	assert.False(t, got.Revoked())

	byKey, err := stores.Inbox.GetAppPasswordByKeyID(ctx, org.ID, ana.ID, "bbbbbbbb")
	require.NoError(t, err)
	assert.Equal(t, laptop.ID, byKey.ID)
	_, err = stores.Inbox.GetAppPasswordByKeyID(ctx, org.ID, ana.ID, "cccccccc")
	require.ErrorIs(t, err, model.ErrNotFound, "a key id of another mailbox")
	_, err = stores.Inbox.GetAppPassword(ctx, org.ID, bob.ID, phone.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "an app password of another mailbox")

	dupID := newAppPassword(t, ana, "dddddddd", 6)
	dupID.ID = phone.ID
	require.ErrorIs(t, stores.Inbox.CreateAppPassword(ctx, org.ID, dupID), model.ErrConflict, "id taken")
	dupKey := newAppPassword(t, ana, "aaaaaaaa", 6)
	require.ErrorIs(t, stores.Inbox.CreateAppPassword(ctx, org.ID, dupKey), model.ErrConflict, "key id taken in the mailbox")
	invalid := newAppPassword(t, ana, "short", 6)
	require.ErrorIs(t, stores.Inbox.CreateAppPassword(ctx, org.ID, invalid), model.ErrInvalid)

	page, err := stores.Inbox.ListAppPasswords(ctx, org.ID, ana.ID, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	assert.Equal(t, laptop.ID, page.Items[0].ID, "newest first")
	assert.Equal(t, phone.ID, page.Items[1].ID)
	first, err := stores.Inbox.ListAppPasswords(ctx, org.ID, ana.ID, model.PageRequest{Size: 1})
	require.NoError(t, err)
	require.Len(t, first.Items, 1)
	require.NotEmpty(t, first.NextCursor)
	second, err := stores.Inbox.ListAppPasswords(ctx, org.ID, ana.ID, model.PageRequest{Size: 1, Cursor: first.NextCursor})
	require.NoError(t, err)
	require.Len(t, second.Items, 1)
	assert.Equal(t, phone.ID, second.Items[0].ID)
	assert.Empty(t, second.NextCursor)

	n, err := stores.Inbox.CountActiveAppPasswords(ctx, org.ID, ana.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	require.NoError(t, stores.Inbox.LockMailboxAppPasswords(ctx, org.ID, ana.ID))
	require.ErrorIs(t, stores.Inbox.LockMailboxAppPasswords(ctx, org.ID, model.NewMailboxID(newUUID(t))), model.ErrNotFound)

	require.NoError(t, stores.Inbox.TouchAppPassword(ctx, org.ID, phone.ID, at(10)))
	require.NoError(t, stores.Inbox.TouchAppPassword(ctx, org.ID, phone.ID, at(8)))
	got, err = stores.Inbox.GetAppPassword(ctx, org.ID, ana.ID, phone.ID)
	require.NoError(t, err)
	sameTime(t, at(10), got.LastUsedAt)
	require.ErrorIs(t, stores.Inbox.TouchAppPassword(ctx, org.ID, model.NewAppPasswordID(newUUID(t)), at(10)), model.ErrNotFound)

	revoked, err := stores.Inbox.RevokeAppPassword(ctx, org.ID, ana.ID, laptop.ID, at(11))
	require.NoError(t, err)
	assert.True(t, revoked.Revoked())
	sameTime(t, at(11), revoked.RevokedAt)
	again, err := stores.Inbox.RevokeAppPassword(ctx, org.ID, ana.ID, laptop.ID, at(12))
	require.NoError(t, err)
	sameTime(t, at(11), again.RevokedAt)
	_, err = stores.Inbox.RevokeAppPassword(ctx, org.ID, ana.ID, model.NewAppPasswordID(newUUID(t)), at(12))
	require.ErrorIs(t, err, model.ErrNotFound)
	byKey, err = stores.Inbox.GetAppPasswordByKeyID(ctx, org.ID, ana.ID, "bbbbbbbb")
	require.NoError(t, err)
	assert.True(t, byKey.Revoked(), "a revoked app password is still found, so the caller can refuse it")

	n, err = stores.Inbox.CountActiveAppPasswords(ctx, org.ID, ana.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "revoked ones do not count")
	active, err := stores.Inbox.ListActiveAppPasswords(ctx, org.ID, []model.MailboxID{ana.ID, bob.ID})
	require.NoError(t, err)
	require.Len(t, active[ana.ID], 1)
	assert.Equal(t, phone.ID, active[ana.ID][0].ID)
	require.Len(t, active[bob.ID], 1)
	assert.Equal(t, testArgonHash, active[bob.ID][0].SecretHash)

	// Another organization sees and changes nothing.
	_, err = stores.Inbox.GetAppPassword(ctx, other.ID, ana.ID, phone.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Inbox.GetAppPasswordByKeyID(ctx, other.ID, ana.ID, "aaaaaaaa")
	require.ErrorIs(t, err, model.ErrNotFound)
	foreignList, err := stores.Inbox.ListAppPasswords(ctx, other.ID, ana.ID, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, foreignList.Items)
	_, err = stores.Inbox.RevokeAppPassword(ctx, other.ID, ana.ID, phone.ID, at(13))
	require.ErrorIs(t, err, model.ErrNotFound)
	require.ErrorIs(t, stores.Inbox.TouchAppPassword(ctx, other.ID, phone.ID, at(13)), model.ErrNotFound)
	foreign := newAppPassword(t, ana, "eeeeeeee", 6)
	foreign.OrgID = other.ID
	require.ErrorIs(t, stores.Inbox.CreateAppPassword(ctx, other.ID, foreign), model.ErrNotFound, "another tenant's mailbox")
	foreignActive, err := stores.Inbox.ListActiveAppPasswords(ctx, other.ID, []model.MailboxID{ana.ID})
	require.NoError(t, err)
	assert.Empty(t, foreignActive)
	got, err = stores.Inbox.GetAppPassword(ctx, org.ID, ana.ID, phone.ID)
	require.NoError(t, err)
	assert.False(t, got.Revoked(), "the other organization's revoke did nothing")

	// Deleting the mailbox deletes its app passwords.
	require.NoError(t, stores.Inbox.DeleteMailbox(ctx, org.ID, domain.ID, ana.ID))
	_, err = stores.Inbox.GetAppPassword(ctx, org.ID, ana.ID, phone.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
}
