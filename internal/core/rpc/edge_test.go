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

func edgeClient(t *testing.T, unsub rpc.UnsubscribeUseCases, mta rpc.MTASTSUseCases) corev1connect.EdgeServiceClient {
	t.Helper()
	edgeAuth, err := rpc.NewServiceToken(rpc.EdgeService, edgeToken)
	require.NoError(t, err)
	workerAuth, err := rpc.NewServiceToken(rpc.WorkerService, svcToken)
	require.NoError(t, err)
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator: tenantAuth{}, ServiceAuthenticator: workerAuth,
		DeliveryEvents:    rpc.NewDeliveryEventHandler(&fakeResults{}, nil),
		EdgeAuthenticator: edgeAuth, Edge: rpc.NewEdgeHandler(unsub, mta, nil),
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return corev1connect.NewEdgeServiceClient(srv.Client(), srv.URL)
}

func TestEdgeService(t *testing.T) {
	t.Parallel()
	unsubscriber, mtaSTS := &fakeUnsub{already: true}, &fakeMTASTS{}
	client := edgeClient(t, unsubscriber, mtaSTS)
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

	unsubscriber.err, mtaSTS.err = model.ErrNotFound, model.ErrNotFound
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
	c := edgeClient(t, unsubscriber, &fakeMTASTS{})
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
	h := rpc.NewEdgeHandler(&fakeUnsub{}, &fakeMTASTS{}, nil)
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
	c := edgeClient(t, nil, &fakeMTASTS{})
	_, err := c.Unsubscribe(t.Context(), withToken(&corev1.UnsubscribeRequest{Token: "t"}, edgeToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "no token was ever issued")
	_, err = c.CheckUnsubscribeToken(t.Context(), withToken(&corev1.CheckUnsubscribeTokenRequest{Token: "t"}, edgeToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func TestEdgeNeedsAuthenticator(t *testing.T) {
	t.Parallel()
	err := rpc.Mount(http.NewServeMux(), rpc.Services{
		Authenticator: tenantAuth{}, Edge: rpc.NewEdgeHandler(nil, &fakeMTASTS{}, nil),
	})
	require.Error(t, err)
}
