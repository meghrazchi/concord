package rpc_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestAppPasswordsEndToEnd(t *testing.T) {
	t.Parallel()
	clients := newInboxServer(t, model.ScopeInboxRead, model.ScopeInboxWrite, model.ScopeInboxCredential)
	ctx := t.Context()
	dom := clients.domain
	_, err := clients.tenant.UpdateInboundSettings(ctx, bearer("key", &corev1.UpdateInboundSettingsRequest{DomainId: dom, Enabled: true}))
	require.NoError(t, err)
	mb, err := clients.tenant.CreateMailbox(ctx, bearer("key", &corev1.CreateMailboxRequest{DomainId: dom, LocalPart: "ana", IdempotencyKey: "m1"}))
	require.NoError(t, err)
	mailboxID := mb.Msg.GetMailbox().GetId()

	created, err := clients.tenant.CreateAppPassword(ctx, bearer("key", &corev1.CreateAppPasswordRequest{
		DomainId: dom, MailboxId: mailboxID, Label: "Phone", IdempotencyKey: "p1",
	}))
	require.NoError(t, err)
	assert.Len(t, created.Msg.GetSecret(), model.AppPasswordLen, "the secret is returned once")
	apw := created.Msg.GetAppPassword()
	assert.Equal(t, "Phone", apw.GetLabel())
	assert.Equal(t, mailboxID, apw.GetMailboxId())

	listed, err := clients.tenant.ListAppPasswords(ctx, bearer("key", &corev1.ListAppPasswordsRequest{DomainId: dom, MailboxId: mailboxID}))
	require.NoError(t, err)
	require.Len(t, listed.Msg.GetAppPasswords(), 1)
	assert.Equal(t, apw.GetId(), listed.Msg.GetAppPasswords()[0].GetId())

	// The sync service carries the hash, for the inbox credential only.
	synced, err := clients.sync.ListDomainMailboxes(ctx, bearer(inboxToken, &corev1.ListDomainMailboxesRequest{OrgId: delivOrg, DomainId: dom}))
	require.NoError(t, err)
	require.Len(t, synced.Msg.GetAppPasswords(), 1)
	hashes := synced.Msg.GetAppPasswords()[0]
	assert.Equal(t, mailboxID, hashes.GetMailboxId())
	require.Len(t, hashes.GetHashes(), 1)
	assert.Contains(t, hashes.GetHashes()[0].GetSecretHash(), "$argon2id$")
	assert.NotContains(t, hashes.GetHashes()[0].GetSecretHash(), created.Msg.GetSecret())
	_, err = clients.sync.ListDomainMailboxes(ctx, bearer("key", &corev1.ListDomainMailboxesRequest{OrgId: delivOrg, DomainId: dom}))
	requireReason(t, err, reason.Unauthenticated)

	revoked, err := clients.tenant.RevokeAppPassword(ctx, bearer("key", &corev1.RevokeAppPasswordRequest{
		DomainId: dom, MailboxId: mailboxID, AppPasswordId: apw.GetId(), IdempotencyKey: "r1",
	}))
	require.NoError(t, err)
	assert.NotNil(t, revoked.Msg.GetAppPassword().GetRevokeTime())
	synced, err = clients.sync.ListDomainMailboxes(ctx, bearer(inboxToken, &corev1.ListDomainMailboxesRequest{OrgId: delivOrg, DomainId: dom}))
	require.NoError(t, err)
	assert.Empty(t, synced.Msg.GetAppPasswords(), "a revoked password is no longer synced")
}

func TestAppPasswordsRequireScopes(t *testing.T) {
	t.Parallel()
	clients := newInboxServer(t, model.ScopeInboxRead, model.ScopeInboxWrite)
	ctx := t.Context()
	req := func() (*corev1.CreateAppPasswordRequest, *corev1.RevokeAppPasswordRequest) {
		return &corev1.CreateAppPasswordRequest{DomainId: clients.domain, MailboxId: "mbx_x", Label: "x", IdempotencyKey: "k"},
			&corev1.RevokeAppPasswordRequest{DomainId: clients.domain, MailboxId: "mbx_x", AppPasswordId: "apw_x", IdempotencyKey: "k"}
	}
	create, revoke := req()
	_, err := clients.tenant.CreateAppPassword(ctx, bearer("key", create))
	requireReason(t, err, reason.UnauthorizedScope)
	_, err = clients.tenant.RevokeAppPassword(ctx, bearer("key", revoke))
	requireReason(t, err, reason.UnauthorizedScope)
	_, err = clients.tenant.ListAppPasswords(ctx, bearer("key", &corev1.ListAppPasswordsRequest{DomainId: clients.domain, MailboxId: "mbx_x"}))
	requireReason(t, err, reason.InvalidArgument)
}
