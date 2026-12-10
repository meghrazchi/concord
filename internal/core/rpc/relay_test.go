package rpc_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var relayToken = strings.Repeat("r", 40)

// fakeRelay records what the handler passes to the use case.
type fakeRelay struct {
	env  message.RelayEnvelope
	body string
	err  error
}

func (f *fakeRelay) RelayMessage(_ context.Context, env message.RelayEnvelope, body io.Reader) (message.Result, error) {
	f.env = env
	b, err := io.ReadAll(body)
	if err != nil {
		return message.Result{}, err
	}
	f.body = string(b)
	if f.err != nil {
		return message.Result{}, f.err
	}
	return message.Result{MessageID: "msg_1", Recipients: []message.RecipientResult{{Email: "bob@example.org", Status: model.RecipientQueued}}}, nil
}

func newRelayClient(t *testing.T, uc *fakeRelay) corev1connect.MailboxRelayServiceClient {
	t.Helper()
	relayAuth, err := rpc.NewServiceToken(rpc.RelayService, relayToken)
	require.NoError(t, err)
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		// A tenant key that holds every scope: it must still be refused.
		Authenticator: identStubAuth{p: model.Principal{OrgID: delivOrg, CredentialID: "key_1", Scopes: model.AllScopes()}},
		Relay:         rpc.NewRelayHandler(uc, nil), RelayAuthenticator: relayAuth,
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return corev1connect.NewMailboxRelayServiceClient(srv.Client(), srv.URL)
}

func relayEnvelopeFrame() *corev1.RelayMessageRequest {
	return &corev1.RelayMessageRequest{Frame: &corev1.RelayMessageRequest_Envelope{Envelope: &corev1.RelayEnvelope{
		MailFrom: "ana@acme.example", RcptTo: []string{"bob@example.org"}, IdempotencyKey: "<1@acme.example>",
	}}}
}

func relayChunkFrame(s string) *corev1.RelayMessageRequest {
	return &corev1.RelayMessageRequest{Frame: &corev1.RelayMessageRequest_Chunk{Chunk: []byte(s)}}
}

func relay(t *testing.T, c corev1connect.MailboxRelayServiceClient, token string, frames ...*corev1.RelayMessageRequest) (*connect.Response[corev1.RelayMessageResponse], error) {
	t.Helper()
	stream := c.RelayMessage(t.Context())
	if token != "" {
		stream.RequestHeader().Set("Authorization", "Bearer "+token)
	}
	for _, frame := range frames {
		if err := stream.Send(frame); err != nil {
			break
		}
	}
	return stream.CloseAndReceive()
}

func TestRelayMessage(t *testing.T) {
	t.Parallel()
	uc := &fakeRelay{}
	c := newRelayClient(t, uc)
	res, err := relay(t, c, relayToken, relayEnvelopeFrame(), relayChunkFrame("From: a"), relayChunkFrame(""), relayChunkFrame("na\r\n"))
	require.NoError(t, err)
	assert.Equal(t, "msg_1", res.Msg.GetMessageId())
	require.Len(t, res.Msg.GetRecipients(), 1)
	assert.Equal(t, corev1.RecipientStatus_RECIPIENT_STATUS_QUEUED, res.Msg.GetRecipients()[0].GetStatus())
	assert.Equal(t, message.RelayEnvelope{MailFrom: "ana@acme.example", RcptTo: []string{"bob@example.org"}, IdempotencyKey: "<1@acme.example>"}, uc.env)
	assert.Equal(t, "From: ana\r\n", uc.body)
}

func TestRelayRefusesEveryOtherCredential(t *testing.T) {
	t.Parallel()
	c := newRelayClient(t, &fakeRelay{})
	// "a tenant key" is any non-service token: the stub tenant authenticator
	// would accept it on a tenant service, the relay's service interceptor
	// does not.
	for name, token := range map[string]string{"tenant key": "concord_live_x", "worker token": workerToken, "inbox token": inboxToken, "none": ""} {
		_, err := relay(t, c, token, relayEnvelopeFrame(), relayChunkFrame("x"))
		requireReason(t, err, reason.Unauthenticated)
		assert.Error(t, err, name)
	}
}

func TestRelayHandlerChecksThePrincipalName(t *testing.T) {
	t.Parallel()
	h := rpc.NewRelayHandler(&fakeRelay{}, nil)
	// Reaching the handler as another service principal (a wiring mistake)
	// is refused, as is reaching it without one.
	for name, ctx := range map[string]context.Context{
		"worker service": rpc.WithServicePrincipal(t.Context(), rpc.ServicePrincipal{Name: rpc.WorkerService}),
		"no principal":   t.Context(),
	} {
		_, err := h.RelayMessage(ctx, nil)
		requireReason(t, err, reason.UnauthorizedScope)
		assert.Error(t, err, name)
	}
}

func TestRelayFramingErrors(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", rpc.MaxSubmitChunk+1)
	cases := []struct {
		name   string
		frames []*corev1.RelayMessageRequest
	}{
		{"no frames", nil},
		{"chunk first", []*corev1.RelayMessageRequest{relayChunkFrame("From: a")}},
		{"second envelope", []*corev1.RelayMessageRequest{relayEnvelopeFrame(), relayChunkFrame("From: a"), relayEnvelopeFrame()}},
		{"chunk too large", []*corev1.RelayMessageRequest{relayEnvelopeFrame(), relayChunkFrame(big)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := relay(t, newRelayClient(t, &fakeRelay{}), relayToken, tc.frames...)
			requireReason(t, err, reason.InvalidArgument)
		})
	}
}

func TestRelayUseCaseErrorsKeepTheirReason(t *testing.T) {
	t.Parallel()
	refusal := &model.RejectionError{Reason: reason.DomainNotAligned, Message: "not allowed"}
	_, err := relay(t, newRelayClient(t, &fakeRelay{err: refusal}), relayToken, relayEnvelopeFrame(), relayChunkFrame("x"))
	requireReason(t, err, reason.DomainNotAligned)
}

func TestRelayMountRequiresAuthenticator(t *testing.T) {
	t.Parallel()
	err := rpc.Mount(http.NewServeMux(), rpc.Services{Authenticator: identStubAuth{}, Relay: rpc.NewRelayHandler(&fakeRelay{}, nil)})
	require.Error(t, err)
}
