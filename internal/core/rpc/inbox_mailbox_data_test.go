package rpc_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestMailboxDataRequestsEndToEnd(t *testing.T) {
	t.Parallel()
	clients := newInboxServer(t, model.ScopeInboxRead, model.ScopeInboxWrite)
	ctx := t.Context()
	dom := clients.domain
	_, err := clients.tenant.UpdateInboundSettings(ctx, bearer("key", &corev1.UpdateInboundSettingsRequest{DomainId: dom, Enabled: true}))
	require.NoError(t, err)
	mb, err := clients.tenant.CreateMailbox(ctx, bearer("key", &corev1.CreateMailboxRequest{DomainId: dom, LocalPart: "ana", IdempotencyKey: "m1"}))
	require.NoError(t, err)
	mailboxID := mb.Msg.GetMailbox().GetId()

	up, err := clients.tenant.UpdateMailbox(ctx, bearer("key", &corev1.UpdateMailboxRequest{DomainId: dom, MailboxId: mailboxID, RetentionDays: proto.Int32(30)}))
	require.NoError(t, err)
	assert.Equal(t, int32(30), up.Msg.GetMailbox().GetRetentionDays())
	synced, err := clients.sync.ListDomainMailboxes(ctx, bearer(inboxToken, &corev1.ListDomainMailboxesRequest{OrgId: delivOrg, DomainId: dom}))
	require.NoError(t, err)
	assert.Equal(t, int32(30), synced.Msg.GetMailboxes()[0].GetRetentionDays(), "the reconciler's desired state carries the retention")

	created, err := clients.tenant.CreateMailboxDataRequest(ctx, bearer("key", &corev1.CreateMailboxDataRequestRequest{
		DomainId: dom, MailboxId: mailboxID, Kind: corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_EXPORT,
	}))
	require.NoError(t, err)
	request := created.Msg.GetRequest()
	assert.Equal(t, corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_PENDING, request.GetStatus())
	_, err = clients.tenant.CreateMailboxDataRequest(ctx, bearer("key", &corev1.CreateMailboxDataRequestRequest{DomainId: dom, MailboxId: mailboxID}))
	requireReason(t, err, reason.InvalidArgument)

	work, err := clients.sync.ListDomainMailboxDataWork(ctx, bearer(inboxToken, &corev1.ListDomainMailboxDataWorkRequest{OrgId: delivOrg, DomainId: dom}))
	require.NoError(t, err)
	require.Len(t, work.Msg.GetWork(), 1)
	assert.Equal(t, "ana@acme.example", work.Msg.GetWork()[0].GetAddress())

	done, err := clients.sync.CompleteMailboxDataRequest(ctx, bearer(inboxToken, &corev1.CompleteMailboxDataRequestRequest{
		OrgId: delivOrg, MailboxId: mailboxID, RequestId: request.GetId(), Status: corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_COMPLETED,
		MessageCount: 4, SizeBytes: 100, DownloadUrl: "https://files.example/e?sig=1", ExpireTime: timestamppb.New(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)),
	}))
	require.NoError(t, err)
	assert.True(t, done.Msg.GetApplied())

	got, err := clients.tenant.GetMailboxDataRequest(ctx, bearer("key", &corev1.GetMailboxDataRequestRequest{
		DomainId: dom, MailboxId: mailboxID, RequestId: request.GetId(),
	}))
	require.NoError(t, err)
	assert.Equal(t, corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_COMPLETED, got.Msg.GetRequest().GetStatus())
	assert.Equal(t, int64(4), got.Msg.GetRequest().GetMessageCount())
	listed, err := clients.tenant.ListMailboxDataRequests(ctx, bearer("key", &corev1.ListMailboxDataRequestsRequest{DomainId: dom, MailboxId: mailboxID}))
	require.NoError(t, err)
	assert.Len(t, listed.Msg.GetRequests(), 1)
}

func TestMailboxDataRequestsRequireTheRightCredentials(t *testing.T) {
	t.Parallel()
	clients := newInboxServer(t, model.ScopeInboxRead)
	ctx := t.Context()
	dom := clients.domain
	_, err := clients.tenant.CreateMailboxDataRequest(ctx, bearer("key", &corev1.CreateMailboxDataRequestRequest{
		DomainId: dom, MailboxId: "mbx_x", Kind: corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_ERASE,
	}))
	requireReason(t, err, reason.UnauthorizedScope)

	for name, token := range map[string]string{"tenant key": "key", "worker token": workerToken, "none": ""} {
		_, err = clients.sync.ListDomainMailboxDataWork(ctx, bearer(token, &corev1.ListDomainMailboxDataWorkRequest{}))
		require.Error(t, err, name)
		_, err = clients.sync.CompleteMailboxDataRequest(ctx, bearer(token, &corev1.CompleteMailboxDataRequestRequest{}))
		require.Error(t, err, name)
	}
}
