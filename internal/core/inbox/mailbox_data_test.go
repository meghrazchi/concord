package inbox_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/model"
)

type dataFixture struct {
	*fixture
	ana inbox.MailboxView
}

func newDataFixture(t *testing.T) *dataFixture {
	t.Helper()
	env := newFixture(t)
	env.enable(env.adminA, env.domA)
	return &dataFixture{fixture: env, ana: env.mailbox(env.adminA, env.domA, "ana")}
}

func (env *dataFixture) request(kind model.MailboxDataRequestKind) model.MailboxDataRequest {
	env.t.Helper()
	request, err := env.svc.RequestMailboxData(env.t.Context(), env.adminA, string(env.domA.ID), string(env.ana.ID), kind, key())
	require.NoError(env.t, err)
	return request
}

func (env *dataFixture) auditActions() []string {
	env.t.Helper()
	page, err := env.mem.Stores().Audit.ListAudit(env.t.Context(), env.orgA, model.AuditFilter{}, model.PageRequest{Size: 100})
	require.NoError(env.t, err)
	actions := make([]string, len(page.Items))
	for i := range page.Items {
		actions[i] = page.Items[i].Action
	}
	return actions
}

func TestMailboxRetentionIsUpdatedAndValidated(t *testing.T) {
	t.Parallel()
	env := newDataFixture(t)
	days := 90
	updated, err := env.svc.UpdateMailbox(t.Context(), env.adminA, inbox.UpdateMailboxInput{
		DomainID: string(env.domA.ID), MailboxID: string(env.ana.ID), RetentionDays: &days, IdempotencyKey: key(),
	})
	require.NoError(t, err)
	assert.Equal(t, 90, updated.RetentionDays)

	keep := 0
	updated, err = env.svc.UpdateMailbox(t.Context(), env.adminA, inbox.UpdateMailboxInput{
		DomainID: string(env.domA.ID), MailboxID: string(env.ana.ID), RetentionDays: &keep, IdempotencyKey: key(),
	})
	require.NoError(t, err)
	assert.Zero(t, updated.RetentionDays, "0 keeps mail")

	for _, bad := range []int{-1, model.MaxRetentionDays + 1} {
		_, err = env.svc.UpdateMailbox(t.Context(), env.adminA, inbox.UpdateMailboxInput{
			DomainID: string(env.domA.ID), MailboxID: string(env.ana.ID), RetentionDays: &bad, IdempotencyKey: key(),
		})
		require.ErrorIs(t, err, model.ErrInvalid, "retention %d", bad)
	}
	listed, err := env.svc.ListDomainMailboxes(t.Context(), string(env.orgA), string(env.domA.ID), model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, listed.Items, 1)
	assert.Zero(t, listed.Items[0].RetentionDays, "the reconciler's desired state carries the retention")
}

func TestRequestMailboxDataIsPendingAndAudited(t *testing.T) {
	t.Parallel()
	env := newDataFixture(t)
	erase := env.request(model.DataRequestErase)
	assert.Equal(t, model.DataRequestPending, erase.Status)
	assert.Equal(t, env.ana.ID, erase.MailboxID)
	assert.Equal(t, "key_a", erase.RequestedBy)

	again := env.request(model.DataRequestErase)
	assert.Equal(t, erase.ID, again.ID, "a pending request of the kind is returned instead of a second one")
	export := env.request(model.DataRequestExport)
	assert.NotEqual(t, erase.ID, export.ID)

	actions := env.auditActions()
	assert.Equal(t, 1, countOf(actions, inbox.ActionMailboxEraseRequest), "only a new request is audited")
	assert.Equal(t, 1, countOf(actions, inbox.ActionMailboxExportRequest))

	got, err := env.svc.GetMailboxDataRequest(t.Context(), env.adminA, string(env.domA.ID), string(env.ana.ID), string(erase.ID))
	require.NoError(t, err)
	assert.Equal(t, erase.ID, got.ID)
	page, err := env.svc.ListMailboxDataRequests(t.Context(), env.adminA, string(env.domA.ID), string(env.ana.ID), model.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, page.Items, 2)
}

func countOf(items []string, want string) int {
	n := 0
	for _, item := range items {
		if item == want {
			n++
		}
	}
	return n
}

func TestMailboxDataRequestAuthorization(t *testing.T) {
	t.Parallel()
	env := newDataFixture(t)
	request := env.request(model.DataRequestExport)
	domainID, mailboxID := string(env.domA.ID), string(env.ana.ID)

	readOnly := env.adminA
	readOnly.Scopes = []model.Scope{model.ScopeInboxRead}
	_, err := env.svc.RequestMailboxData(t.Context(), readOnly, domainID, mailboxID, model.DataRequestErase, "")
	require.ErrorIs(t, err, model.ErrPermissionDenied, "erasing needs inbox:write")
	_, err = env.svc.GetMailboxDataRequest(t.Context(), readOnly, domainID, mailboxID, string(request.ID))
	require.NoError(t, err, "reading needs inbox:read")
	noScope := env.adminA
	noScope.Scopes = []model.Scope{model.ScopeMailSearch}
	_, err = env.svc.GetMailboxDataRequest(t.Context(), noScope, domainID, mailboxID, string(request.ID))
	require.ErrorIs(t, err, model.ErrPermissionDenied)

	// Another organization sees nothing and can request nothing.
	_, err = env.svc.RequestMailboxData(t.Context(), env.adminB, domainID, mailboxID, model.DataRequestErase, "")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = env.svc.GetMailboxDataRequest(t.Context(), env.adminB, domainID, mailboxID, string(request.ID))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = env.svc.ListMailboxDataRequests(t.Context(), env.adminB, domainID, mailboxID, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrNotFound)

	// A credential bound to another domain of the organization is refused.
	bound := env.adminA
	bound.DomainID = env.domA2.ID
	_, err = env.svc.RequestMailboxData(t.Context(), bound, domainID, mailboxID, model.DataRequestErase, "")
	require.ErrorIs(t, err, model.ErrNotFound)

	_, err = env.svc.RequestMailboxData(t.Context(), env.adminA, domainID, mailboxID, "wipe", "")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = env.svc.RequestMailboxData(t.Context(), env.adminA, domainID, string(model.NewMailboxID(env.uuid())), model.DataRequestErase, "")
	require.ErrorIs(t, err, model.ErrNotFound, "an unknown mailbox")
	_, err = env.svc.RequestMailboxData(t.Context(), env.adminA, domainID, "garbage", model.DataRequestErase, "")
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestMailboxDataWorkAndCompletion(t *testing.T) {
	t.Parallel()
	env := newDataFixture(t)
	erase, export := env.request(model.DataRequestErase), env.request(model.DataRequestExport)
	orgID, domainID, mailboxID := string(env.orgA), string(env.domA.ID), string(env.ana.ID)

	work, err := env.svc.ListDomainMailboxDataWork(t.Context(), orgID, domainID)
	require.NoError(t, err)
	require.Len(t, work, 2)
	assert.Equal(t, "ana@acme.example", work[0].Address)
	_, err = env.svc.ListDomainMailboxDataWork(t.Context(), string(env.orgB), domainID)
	require.ErrorIs(t, err, model.ErrNotFound, "the domain must belong to the named organization")

	done, err := env.svc.CompleteMailboxDataRequest(t.Context(), orgID, mailboxID, string(erase.ID), model.MailboxDataResult{
		Status: model.DataRequestCompleted, MessageCount: 12,
	})
	require.NoError(t, err)
	assert.True(t, done)
	again, err := env.svc.CompleteMailboxDataRequest(t.Context(), orgID, mailboxID, string(erase.ID), model.MailboxDataResult{Status: model.DataRequestCompleted})
	require.NoError(t, err)
	assert.False(t, again, "a finished request is left alone")

	tooLong := env.clock.Now().Add(model.ExportLinkTTL + model.ExportLinkSlack + time.Minute)
	_, err = env.svc.CompleteMailboxDataRequest(t.Context(), orgID, mailboxID, string(export.ID), model.MailboxDataResult{
		Status: model.DataRequestCompleted, DownloadURL: "https://files.example/e?sig=1", ExpiresAt: tooLong,
	})
	require.ErrorIs(t, err, model.ErrInvalid, "a link may not outlive the export link lifetime")

	expires := env.clock.Now().Add(model.ExportLinkTTL)
	done, err = env.svc.CompleteMailboxDataRequest(t.Context(), orgID, mailboxID, string(export.ID), model.MailboxDataResult{
		Status: model.DataRequestCompleted, MessageCount: 3, SizeBytes: 900, DownloadURL: "https://files.example/e?sig=1", ExpiresAt: expires,
	})
	require.NoError(t, err)
	assert.True(t, done)

	got, err := env.svc.GetMailboxDataRequest(t.Context(), env.adminA, domainID, mailboxID, string(export.ID))
	require.NoError(t, err)
	assert.Equal(t, "https://files.example/e?sig=1", got.DownloadURL)
	assert.Equal(t, int64(3), got.MessageCount)

	work, err = env.svc.ListDomainMailboxDataWork(t.Context(), orgID, domainID)
	require.NoError(t, err)
	assert.Empty(t, work, "nothing is due until the export link expires")

	env.clock.Advance(model.ExportLinkTTL + time.Minute)
	got, err = env.svc.GetMailboxDataRequest(t.Context(), env.adminA, domainID, mailboxID, string(export.ID))
	require.NoError(t, err)
	assert.Empty(t, got.DownloadURL, "an expired link is never handed out, even before the file is deleted")
	work, err = env.svc.ListDomainMailboxDataWork(t.Context(), orgID, domainID)
	require.NoError(t, err)
	require.Len(t, work, 1)
	assert.Equal(t, export.ID, work[0].ID)

	done, err = env.svc.CompleteMailboxDataRequest(t.Context(), orgID, mailboxID, string(export.ID), model.MailboxDataResult{Status: model.DataRequestExpired})
	require.NoError(t, err)
	assert.True(t, done)

	actions := env.auditActions()
	assert.Equal(t, 1, countOf(actions, inbox.ActionMailboxEraseDone))
	assert.Equal(t, 1, countOf(actions, inbox.ActionMailboxExportDone))
	assert.Equal(t, 1, countOf(actions, inbox.ActionMailboxExportExpired))
}

func TestMailboxDataCompletionRejectsBadResults(t *testing.T) {
	t.Parallel()
	env := newDataFixture(t)
	erase, export := env.request(model.DataRequestErase), env.request(model.DataRequestExport)
	orgID, mailboxID := string(env.orgA), string(env.ana.ID)

	cases := map[string]struct {
		request model.MailboxDataRequest
		result  model.MailboxDataResult
	}{
		"export without a link":    {export, model.MailboxDataResult{Status: model.DataRequestCompleted}},
		"erase with a link":        {erase, model.MailboxDataResult{Status: model.DataRequestCompleted, DownloadURL: "https://x.example/y", ExpiresAt: epoch}},
		"failed without a code":    {export, model.MailboxDataResult{Status: model.DataRequestFailed}},
		"failed with a free code":  {export, model.MailboxDataResult{Status: model.DataRequestFailed, FailureCode: "disk full at /srv/ana"}},
		"a code on a success":      {erase, model.MailboxDataResult{Status: model.DataRequestCompleted, FailureCode: model.DataRequestExportFailed}},
		"pending is not a result":  {erase, model.MailboxDataResult{Status: model.DataRequestPending}},
		"an erase does not expire": {erase, model.MailboxDataResult{Status: model.DataRequestExpired}},
		"negative count":           {erase, model.MailboxDataResult{Status: model.DataRequestCompleted, MessageCount: -1}},
	}
	t.Run("rejected", func(t *testing.T) {
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				_, err := env.svc.CompleteMailboxDataRequest(t.Context(), orgID, mailboxID, string(tc.request.ID), tc.result)
				require.ErrorIs(t, err, model.ErrInvalid)
			})
		}
	})

	failed, err := env.svc.CompleteMailboxDataRequest(t.Context(), orgID, mailboxID, string(export.ID), model.MailboxDataResult{
		Status: model.DataRequestFailed, FailureCode: model.DataRequestMailboxMissing,
	})
	require.NoError(t, err)
	assert.True(t, failed)
	assert.Equal(t, 1, countOf(env.auditActions(), inbox.ActionMailboxDataFailed))

	_, err = env.svc.CompleteMailboxDataRequest(t.Context(), string(env.orgB), mailboxID, string(erase.ID), model.MailboxDataResult{Status: model.DataRequestCompleted})
	require.ErrorIs(t, err, model.ErrNotFound, "another organization's call finds nothing")
}

func TestDeletingAMailboxDropsItsRequests(t *testing.T) {
	t.Parallel()
	env := newDataFixture(t)
	env.request(model.DataRequestErase)
	require.NoError(t, env.svc.DeleteMailbox(t.Context(), env.adminA, string(env.domA.ID), string(env.ana.ID), ""))
	work, err := env.svc.ListDomainMailboxDataWork(t.Context(), string(env.orgA), string(env.domA.ID))
	require.NoError(t, err)
	assert.Empty(t, work)
}
