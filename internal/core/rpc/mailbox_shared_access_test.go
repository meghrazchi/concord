package rpc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	coreinbox "github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

type fakeSharedAccess struct {
	got    model.Principal
	access []coreinbox.SharedAccess
	err    error
}

func (f *fakeSharedAccess) SharedAccessOf(_ context.Context, p model.Principal) ([]coreinbox.SharedAccess, error) {
	f.got = p
	return f.access, f.err
}

func authenticateMailboxWith(t *testing.T, shared rpc.SharedAccessProvider) (*corev1.AuthenticateMailboxResponse, error) {
	t.Helper()
	mailbox := model.Principal{
		OrgID: "org_1", Kind: model.CredentialMailbox, DeviceCredentialID: "apw_1", MailboxID: "mbx_1", MailboxAddress: "ana@acme.com",
	}
	auth := rpc.NewMailboxAuthenticator(&recordingAuthenticator{}, &recordingVerifier{principal: mailbox})
	handler := rpc.NewCredentialHandler(nil, nil)
	if shared != nil {
		handler.UseSharedAccess(shared)
	}
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{Authenticator: auth, Credentials: handler}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := corev1connect.NewCredentialServiceClient(srv.Client(), srv.URL)
	token := authn.MailboxBearer("ana@acme.com", "abcdefgh234567abcdefgh234567abcdef")
	resp, err := client.AuthenticateMailbox(t.Context(), bearer(token, &corev1.AuthenticateMailboxRequest{}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func TestAuthenticateMailboxListsSharedMailboxes(t *testing.T) {
	t.Parallel()
	shared := &fakeSharedAccess{access: []coreinbox.SharedAccess{
		{Address: "team@acme.com", Rights: model.ShareRead},
		{Address: "sales@acme.com", Rights: model.ShareReadWrite},
	}}
	resp, err := authenticateMailboxWith(t, shared)
	require.NoError(t, err)
	assert.Equal(t, model.MailboxID("mbx_1"), shared.got.MailboxID, "the core asks about the authenticated mailbox only")
	require.Len(t, resp.GetSharedAccess(), 2)
	assert.Equal(t, "team@acme.com", resp.GetSharedAccess()[0].GetAddress())
	assert.False(t, resp.GetSharedAccess()[0].GetWrite(), "read is read only")
	assert.True(t, resp.GetSharedAccess()[1].GetWrite())
}

func TestAuthenticateMailboxWithoutSharedAccess(t *testing.T) {
	t.Parallel()
	resp, err := authenticateMailboxWith(t, nil)
	require.NoError(t, err)
	assert.Empty(t, resp.GetSharedAccess())

	resp, err = authenticateMailboxWith(t, &fakeSharedAccess{})
	require.NoError(t, err)
	assert.Empty(t, resp.GetSharedAccess())
}

func TestAuthenticateMailboxFailsWhenSharedAccessCannotBeRead(t *testing.T) {
	t.Parallel()
	_, err := authenticateMailboxWith(t, &fakeSharedAccess{err: model.ErrUnavailable})
	requireReason(t, err, reason.Unavailable)
}
