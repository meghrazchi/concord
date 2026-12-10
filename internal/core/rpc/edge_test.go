package rpc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
)

var edgeToken = strings.Repeat("e", 32)

type fakeUnsub struct {
	token, requestID string
	already          bool
	err              error
}

func (f *fakeUnsub) Check(_ context.Context, token string) error {
	f.token = token
	return f.err
}

func (f *fakeUnsub) Unsubscribe(_ context.Context, token, requestID string) (bool, error) {
	f.token, f.requestID = token, requestID
	return f.already, f.err
}

type fakeMTASTS struct {
	name string
	err  error
}

func (f *fakeMTASTS) MTASTSPolicyFor(_ context.Context, name string) (domain.MTASTSPolicy, error) {
	f.name = name
	if f.err != nil {
		return domain.MTASTSPolicy{}, f.err
	}
	return domain.MTASTSPolicy{Mode: "testing", MaxAge: 86400, Text: "version: STSv1\r\n", ID: "abc"}, nil
}

type fakeMailClient struct {
	name string
	err  error
}

func (f *fakeMailClient) MailClientServersFor(_ context.Context, name string) ([]domain.MailClientServer, error) {
	f.name = name
	if f.err != nil {
		return nil, f.err
	}
	return []domain.MailClientServer{
		{Protocol: domain.MailProtocolIMAP, Host: "imap.concord.example", Port: 993, Security: domain.MailSecurityTLS},
		{Protocol: domain.MailProtocolSMTP, Host: "smtp.concord.example", Port: 587, Security: domain.MailSecurityStartTLS},
	}, nil
}

func edgeClient(t *testing.T, unsub rpc.UnsubscribeUseCases, mta rpc.MTASTSUseCases, mailClient rpc.MailClientUseCases) corev1connect.EdgeServiceClient {
	t.Helper()
	edgeAuth, err := rpc.NewServiceToken(rpc.EdgeService, edgeToken)
	require.NoError(t, err)
	workerAuth, err := rpc.NewServiceToken(rpc.WorkerService, svcToken)
	require.NoError(t, err)
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator: tenantAuth{}, ServiceAuthenticator: workerAuth,
		DeliveryEvents:    rpc.NewDeliveryEventHandler(&fakeResults{}, nil),
		EdgeAuthenticator: edgeAuth, Edge: rpc.NewEdgeHandler(unsub, mta, mailClient, nil),
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return corev1connect.NewEdgeServiceClient(srv.Client(), srv.URL)
}

func TestEdgeService(t *testing.T) {
	t.Parallel()
	unsubscriber, mtaSTS, mailClient := &fakeUnsub{already: true}, &fakeMTASTS{}, &fakeMailClient{}
	client := edgeClient(t, unsubscriber, mtaSTS, mailClient)
	ctx := t.Context()

	_, err := client.CheckUnsubscribeToken(ctx, withToken(&corev1.CheckUnsubscribeTokenRequest{Token: "tok"}, edgeToken))
	require.NoError(t, err)
	assert.Equal(t, "tok", unsubscriber.token)

	res, err := client.Unsubscribe(ctx, withToken(&corev1.UnsubscribeRequest{Token: "tok2", RequestId: "req_1"}, edgeToken))
	require.NoError(t, err)
	assert.True(t, res.Msg.GetAlreadyUnsubscribed())
	assert.Equal(t, "req_1", unsubscriber.requestID)

	pol, err := client.GetMTASTSPolicy(ctx, withToken(&corev1.GetMTASTSPolicyRequest{Domain: "acme.test"}, edgeToken))
	require.NoError(t, err)
	assert.Equal(t, "acme.test", mtaSTS.name)
	assert.Equal(t, "version: STSv1\r\n", pol.Msg.GetPolicy())
	assert.Equal(t, "abc", pol.Msg.GetId())
	assert.Equal(t, uint32(86400), pol.Msg.GetMaxAgeSeconds())

	config, err := client.GetMailClientConfig(ctx, withToken(&corev1.GetMailClientConfigRequest{Domain: "acme.test"}, edgeToken))
	require.NoError(t, err)
	assert.Equal(t, "acme.test", mailClient.name)
	require.Len(t, config.Msg.GetServers(), 2)
	assert.Equal(t, corev1.MailClientProtocol_MAIL_CLIENT_PROTOCOL_SMTP, config.Msg.GetServers()[1].GetProtocol())
	assert.Equal(t, uint32(587), config.Msg.GetServers()[1].GetPort())
	assert.Equal(t, corev1.MailClientSecurity_MAIL_CLIENT_SECURITY_STARTTLS, config.Msg.GetServers()[1].GetSecurity())

	unsubscriber.err, mtaSTS.err, mailClient.err = model.ErrNotFound, model.ErrNotFound, model.ErrNotFound
	_, err = client.GetMailClientConfig(ctx, withToken(&corev1.GetMailClientConfigRequest{Domain: "x"}, edgeToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = client.Unsubscribe(ctx, withToken(&corev1.UnsubscribeRequest{Token: "x"}, edgeToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = client.CheckUnsubscribeToken(ctx, withToken(&corev1.CheckUnsubscribeTokenRequest{Token: "x"}, edgeToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = client.GetMTASTSPolicy(ctx, withToken(&corev1.GetMTASTSPolicyRequest{Domain: "x"}, edgeToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	unsubscriber.err = model.ErrUnavailable
	_, err = client.Unsubscribe(ctx, withToken(&corev1.UnsubscribeRequest{Token: "x"}, edgeToken))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

// TestEdgeServiceAuthentication: only the edge token reaches EdgeService;
// tenant keys, the worker token and no token are refused, and the edge
// token reaches no other service-only RPC.
func TestEdgeServiceAuthentication(t *testing.T) {
	t.Parallel()
	unsubscriber := &fakeUnsub{}
	c := edgeClient(t, unsubscriber, &fakeMTASTS{}, &fakeMailClient{})
	for name, tok := range map[string]string{
		"none": "", "tenant key": "concord_live_abc_def", "worker token": svcToken, "wrong": strings.Repeat("x", 32),
	} {
		_, err := c.Unsubscribe(t.Context(), withToken(&corev1.UnsubscribeRequest{Token: "t"}, tok))
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
		_, err = c.GetMTASTSPolicy(t.Context(), withToken(&corev1.GetMTASTSPolicyRequest{Domain: "acme.test"}, tok))
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
		_, err = c.CheckUnsubscribeToken(t.Context(), withToken(&corev1.CheckUnsubscribeTokenRequest{Token: "t"}, tok))
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
	}
	assert.Empty(t, unsubscriber.token, "no unauthenticated call reached the use case")
}

func TestEdgeHandlerRequiresTheEdgePrincipal(t *testing.T) {
	t.Parallel()
	h := rpc.NewEdgeHandler(&fakeUnsub{}, &fakeMTASTS{}, &fakeMailClient{}, nil)
	worker := rpc.WithServicePrincipal(t.Context(), rpc.ServicePrincipal{Name: rpc.WorkerService})
	_, err := h.Unsubscribe(worker, connect.NewRequest(&corev1.UnsubscribeRequest{}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = h.CheckUnsubscribeToken(worker, connect.NewRequest(&corev1.CheckUnsubscribeTokenRequest{}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = h.GetMTASTSPolicy(worker, connect.NewRequest(&corev1.GetMTASTSPolicyRequest{}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = h.Unsubscribe(t.Context(), connect.NewRequest(&corev1.UnsubscribeRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}

func TestEdgeWithoutUnsubscribe(t *testing.T) {
	t.Parallel()
	c := edgeClient(t, nil, &fakeMTASTS{}, &fakeMailClient{})
	_, err := c.Unsubscribe(t.Context(), withToken(&corev1.UnsubscribeRequest{Token: "t"}, edgeToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "no token was ever issued")
	_, err = c.CheckUnsubscribeToken(t.Context(), withToken(&corev1.CheckUnsubscribeTokenRequest{Token: "t"}, edgeToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func TestEdgeNeedsAuthenticator(t *testing.T) {
	t.Parallel()
	err := rpc.Mount(http.NewServeMux(), rpc.Services{
		Authenticator: tenantAuth{}, Edge: rpc.NewEdgeHandler(nil, &fakeMTASTS{}, &fakeMailClient{}, nil),
	})
	require.Error(t, err)
}
