package rpc_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// TestMailboxBearerOnlyServesSMTPSubmission mounts the core with the
// mailbox authenticator and calls it the way each surface does: the REST
// adapter (typed RPCs such as ListMailboxes), MCP and /v1/tools
// (CredentialService.Authenticate) and concord-smtp (AuthenticateMailbox).
func TestMailboxBearerOnlyServesSMTPSubmission(t *testing.T) {
	t.Parallel()
	mailbox := model.Principal{
		OrgID: "org_1", Kind: model.CredentialMailbox, DeviceCredentialID: "apw_1", Scopes: model.AllScopes(),
	}
	auth := rpc.NewMailboxAuthenticator(
		&recordingAuthenticator{principal: model.Principal{OrgID: "org_1", Kind: model.CredentialLive, Scopes: model.AllScopes()}},
		&recordingVerifier{principal: mailbox},
	)
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator: auth,
		Credentials:   rpc.NewCredentialHandler(nil, nil),
		Inbox:         rpc.NewInboxHandler(nil, nil),
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	creds := corev1connect.NewCredentialServiceClient(srv.Client(), srv.URL)
	inbox := corev1connect.NewInboxServiceClient(srv.Client(), srv.URL)
	token := authn.MailboxBearer("ana@acme.com", "abcdefgh234567abcdefgh234567abcdef")
	ctx := t.Context()

	_, err := inbox.ListMailboxes(ctx, bearer(token, &corev1.ListMailboxesRequest{DomainId: "dom_1"}))
	requireReason(t, err, reason.Unauthenticated) // the REST API
	_, err = creds.Authenticate(ctx, bearer(token, &corev1.AuthenticateRequest{}))
	requireReason(t, err, reason.Unauthenticated) // MCP and /v1/tools

	resp, err := creds.AuthenticateMailbox(ctx, bearer(token, &corev1.AuthenticateMailboxRequest{}))
	require.NoError(t, err) // concord-smtp
	assert.Equal(t, corev1.CredentialKind_CREDENTIAL_KIND_MAILBOX, resp.Msg.GetPrincipal().GetKind())
	assert.Equal(t, "apw_1", resp.Msg.GetPrincipal().GetDeviceCredentialId())

	_, err = creds.AuthenticateMailbox(ctx, bearer("concord_live_abcdefghijkl_secret", &corev1.AuthenticateMailboxRequest{}))
	requireReason(t, err, reason.Unauthenticated) // a key is not a mail-client session
}
