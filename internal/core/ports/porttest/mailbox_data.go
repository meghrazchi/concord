package porttest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func newDataRequest(t *testing.T, m model.Mailbox, kind model.MailboxDataRequestKind, n int) model.MailboxDataRequest {
	t.Helper()
	return model.MailboxDataRequest{
		ID: model.NewMailboxDataRequestID(newUUID(t)), OrgID: m.OrgID, DomainID: m.DomainID, MailboxID: m.ID,
		Kind: kind, Status: model.DataRequestPending, RequestedBy: "key_actor", RequestedAt: at(n),
	}
}

// inboxMailboxRetention checks that the retention period is stored with
// the mailbox and validated.
func inboxMailboxRetention(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, stores)
	domain := storedDNSDomain(ctx, t, stores, org.ID, 1)
	ana := newMailbox(t, domain, "ana", 2)
	ana.RetentionDays = 90
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, ana))
	got, err := stores.Inbox.GetMailbox(ctx, org.ID, domain.ID, ana.ID)
	require.NoError(t, err)
	assert.Equal(t, 90, got.RetentionDays)

	got.RetentionDays, got.UpdatedAt = 0, at(3)
	updated, err := stores.Inbox.UpdateMailbox(ctx, org.ID, got)
	require.NoError(t, err)
	assert.Zero(t, updated.RetentionDays, "0 keeps mail")

	got.RetentionDays = model.MaxRetentionDays + 1
	_, err = stores.Inbox.UpdateMailbox(ctx, org.ID, got)
	require.ErrorIs(t, err, model.ErrInvalid)
	ana.ID, ana.LocalPart, ana.RetentionDays = model.NewMailboxID(newUUID(t)), "bob", -1
	require.ErrorIs(t, stores.Inbox.CreateMailbox(ctx, org.ID, ana), model.ErrInvalid)
}

// inboxMailboxDataRequests checks the data request methods of
// ports.InboxStore: creation (one pending request per mailbox and kind),
// lookups, the work list, completion, expiry and isolation between
// organizations.
func inboxMailboxDataRequests(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org, other := newOrg(t, stores), newOrg(t, stores)
	domain := storedDNSDomain(ctx, t, stores, org.ID, 1)
	ana, bob := newMailbox(t, domain, "ana", 2), newMailbox(t, domain, "bob", 2)
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, ana))
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, bob))

	export := newDataRequest(t, ana, model.DataRequestExport, 3)
	created, err := stores.Inbox.CreateMailboxDataRequest(ctx, org.ID, export)
	require.NoError(t, err)
	assert.Equal(t, export.ID, created.ID)
	assert.Equal(t, model.DataRequestPending, created.Status)
	sameTime(t, at(3), created.RequestedAt)

	again, err := stores.Inbox.CreateMailboxDataRequest(ctx, org.ID, newDataRequest(t, ana, model.DataRequestExport, 4))
	require.NoError(t, err)
	assert.Equal(t, export.ID, again.ID, "a pending request of the kind is returned instead of a second one")
	erase, err := stores.Inbox.CreateMailboxDataRequest(ctx, org.ID, newDataRequest(t, ana, model.DataRequestErase, 4))
	require.NoError(t, err)
	assert.NotEqual(t, export.ID, erase.ID, "another kind is another request")
	bobExport, err := stores.Inbox.CreateMailboxDataRequest(ctx, org.ID, newDataRequest(t, bob, model.DataRequestExport, 5))
	require.NoError(t, err)

	_, err = stores.Inbox.CreateMailboxDataRequest(ctx, other.ID, newDataRequest(t, ana, model.DataRequestExport, 6))
	require.Error(t, err, "another organization's mailbox")
	wrongDomain := newDataRequest(t, ana, model.DataRequestErase, 6)
	wrongDomain.DomainID = model.NewDomainID(newUUID(t))
	_, err = stores.Inbox.CreateMailboxDataRequest(ctx, org.ID, wrongDomain)
	require.ErrorIs(t, err, model.ErrNotFound)
	badKind := newDataRequest(t, ana, "wipe", 6)
	_, err = stores.Inbox.CreateMailboxDataRequest(ctx, org.ID, badKind)
	require.ErrorIs(t, err, model.ErrInvalid)

	got, err := stores.Inbox.GetMailboxDataRequest(ctx, org.ID, ana.ID, export.ID)
	require.NoError(t, err)
	assert.Equal(t, model.DataRequestExport, got.Kind)
	_, err = stores.Inbox.GetMailboxDataRequest(ctx, org.ID, bob.ID, export.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "a request of another mailbox")
	_, err = stores.Inbox.GetMailboxDataRequest(ctx, other.ID, ana.ID, export.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "a request of another organization")

	page, err := stores.Inbox.ListMailboxDataRequests(ctx, org.ID, ana.ID, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	assert.Equal(t, erase.ID, page.Items[0].ID, "newest first")

	now := at(100)
	work, err := stores.Inbox.ListDomainMailboxDataWork(ctx, org.ID, domain.ID, now, 10)
	require.NoError(t, err)
	require.Len(t, work, 3)
	assert.Equal(t, export.ID, work[0].ID, "oldest first")
	otherWork, err := stores.Inbox.ListDomainMailboxDataWork(ctx, other.ID, domain.ID, now, 10)
	require.NoError(t, err)
	assert.Empty(t, otherWork)

	// Completion.
	expires := now.Add(model.ExportLinkTTL)
	done := model.MailboxDataResult{Status: model.DataRequestCompleted, MessageCount: 7, SizeBytes: 1024, DownloadURL: "https://files.example/x?sig=1", ExpiresAt: expires}
	applied, err := stores.Inbox.CompleteMailboxDataRequest(ctx, org.ID, ana.ID, export.ID, done, now)
	require.NoError(t, err)
	assert.True(t, applied)
	got, err = stores.Inbox.GetMailboxDataRequest(ctx, org.ID, ana.ID, export.ID)
	require.NoError(t, err)
	assert.Equal(t, model.DataRequestCompleted, got.Status)
	assert.Equal(t, int64(7), got.MessageCount)
	assert.Equal(t, done.DownloadURL, got.DownloadURL)
	sameTime(t, expires, got.ExpiresAt)
	sameTime(t, now, got.CompletedAt)

	applied, err = stores.Inbox.CompleteMailboxDataRequest(ctx, org.ID, ana.ID, export.ID, done, now)
	require.NoError(t, err)
	assert.False(t, applied, "a finished request is left alone")
	_, err = stores.Inbox.CompleteMailboxDataRequest(ctx, org.ID, ana.ID, export.ID, model.MailboxDataResult{Status: "done"}, now)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = stores.Inbox.CompleteMailboxDataRequest(ctx, other.ID, ana.ID, export.ID, done, now)
	require.ErrorIs(t, err, model.ErrNotFound)

	work, err = stores.Inbox.ListDomainMailboxDataWork(ctx, org.ID, domain.ID, now, 10)
	require.NoError(t, err)
	assert.Len(t, work, 2, "a completed export is work again only once it has expired")
	work, err = stores.Inbox.ListDomainMailboxDataWork(ctx, org.ID, domain.ID, expires.Add(time.Second), 10)
	require.NoError(t, err)
	require.Len(t, work, 3)
	assert.Equal(t, export.ID, work[0].ID)

	// A new export can be requested once the first one is finished.
	next, err := stores.Inbox.CreateMailboxDataRequest(ctx, org.ID, newDataRequest(t, ana, model.DataRequestExport, 200))
	require.NoError(t, err)
	assert.NotEqual(t, export.ID, next.ID)

	expired := model.MailboxDataResult{Status: model.DataRequestExpired}
	applied, err = stores.Inbox.CompleteMailboxDataRequest(ctx, org.ID, ana.ID, export.ID, expired, expires.Add(time.Second))
	require.NoError(t, err)
	assert.True(t, applied)
	got, err = stores.Inbox.GetMailboxDataRequest(ctx, org.ID, ana.ID, export.ID)
	require.NoError(t, err)
	assert.Equal(t, model.DataRequestExpired, got.Status)
	assert.Empty(t, got.DownloadURL, "the link is dropped")
	applied, err = stores.Inbox.CompleteMailboxDataRequest(ctx, org.ID, ana.ID, export.ID, expired, expires)
	require.NoError(t, err)
	assert.False(t, applied, "expiring twice changes nothing")

	// Failure and erase results.
	failed := model.MailboxDataResult{Status: model.DataRequestFailed, FailureCode: model.DataRequestMailboxMissing}
	applied, err = stores.Inbox.CompleteMailboxDataRequest(ctx, org.ID, bob.ID, bobExport.ID, failed, now)
	require.NoError(t, err)
	assert.True(t, applied)
	got, err = stores.Inbox.GetMailboxDataRequest(ctx, org.ID, bob.ID, bobExport.ID)
	require.NoError(t, err)
	assert.Equal(t, model.DataRequestFailed, got.Status)
	assert.Equal(t, model.DataRequestMailboxMissing, got.FailureCode)
	_, err = stores.Inbox.CompleteMailboxDataRequest(ctx, org.ID, ana.ID, erase.ID, model.MailboxDataResult{Status: model.DataRequestExpired}, now)
	require.ErrorIs(t, err, model.ErrInvalid, "an erase does not expire")
	applied, err = stores.Inbox.CompleteMailboxDataRequest(ctx, org.ID, ana.ID, erase.ID, model.MailboxDataResult{Status: model.DataRequestCompleted, MessageCount: 3}, now)
	require.NoError(t, err)
	assert.True(t, applied)

	// Deleting the mailbox deletes its requests.
	require.NoError(t, stores.Inbox.DeleteMailbox(ctx, org.ID, domain.ID, ana.ID))
	_, err = stores.Inbox.GetMailboxDataRequest(ctx, org.ID, ana.ID, export.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
}
