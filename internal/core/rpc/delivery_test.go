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
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var workerToken = strings.Repeat("w", 40)

const (
	delivOrg = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	delivMsg = "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
)

type fakeDeliverer struct {
	got  []rpc.DeliveryAttempt
	res  rpc.DeliveryResult
	err  error
	orgs []model.OrgID
}

func (f *fakeDeliverer) Deliver(_ context.Context, orgID model.OrgID, _ model.MessageID, a rpc.DeliveryAttempt) (rpc.DeliveryResult, error) {
	f.got = append(f.got, a)
	f.orgs = append(f.orgs, orgID)
	return f.res, f.err
}

func newDeliveryServer(t *testing.T, uc rpc.DeliveryUseCase) corev1connect.DeliveryServiceClient {
	t.Helper()
	auth, err := rpc.NewServiceToken(rpc.WorkerService, workerToken)
	require.NoError(t, err)
	// The tenant authenticator accepts anything: DeliveryService must not use it.
	tenant := identStubAuth{p: model.Principal{OrgID: delivOrg, Scopes: model.AllScopes()}}
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator: tenant, Delivery: rpc.NewDeliveryHandler(uc, nil), ServiceAuthenticator: auth,
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return corev1connect.NewDeliveryServiceClient(srv.Client(), srv.URL)
}

func deliverReq(token string, m *corev1.DeliverMessageRequest) *connect.Request[corev1.DeliverMessageRequest] {
	req := connect.NewRequest(m)
	if token != "" {
		authn.SetBearerToken(req.Header(), token)
	}
	return req
}

func TestDeliverMessage(t *testing.T) {
	t.Parallel()
	uc := &fakeDeliverer{res: rpc.DeliveryResult{Sent: 2, Delivered: 1, Deferred: 1, Bounced: 3, Complained: 1, Retry: true}}
	c := newDeliveryServer(t, uc)
	resp, err := c.DeliverMessage(t.Context(), deliverReq(workerToken, &corev1.DeliverMessageRequest{
		OrgId: delivOrg, MessageId: delivMsg, Attempt: 3, FinalAttempt: true,
	}))
	require.NoError(t, err)
	assert.Equal(t, []rpc.DeliveryAttempt{{Number: 3, Final: true}}, uc.got)
	assert.Equal(t, []model.OrgID{delivOrg}, uc.orgs, "the organization comes from the request, not a principal")
	o := resp.Msg.GetOutcomes()
	assert.Equal(t, []uint32{2, 1, 1, 3, 1}, []uint32{o.GetSent(), o.GetDelivered(), o.GetDeferred(), o.GetBounced(), o.GetComplained()})
	assert.True(t, resp.Msg.GetRetry())
	assert.False(t, resp.Msg.GetGaveUp())
}

func TestDeliverMessageAuthentication(t *testing.T) {
	t.Parallel()
	deliverer := &fakeDeliverer{}
	c := newDeliveryServer(t, deliverer)
	key, err := authn.Generate(authn.KindLive)
	require.NoError(t, err)
	for name, token := range map[string]string{
		"no credential": "",
		"wrong token":   strings.Repeat("x", 40),
		"tenant key":    key.Reveal(),
		"token prefix":  workerToken[:32],
	} {
		_, err := c.DeliverMessage(t.Context(), deliverReq(token, &corev1.DeliverMessageRequest{OrgId: delivOrg, MessageId: delivMsg}))
		requireReason(t, err, reason.Unauthenticated)
		assert.Empty(t, deliverer.got, name)
	}
}

func TestDeliverMessageErrors(t *testing.T) {
	t.Parallel()
	uc := &fakeDeliverer{err: model.ErrUnavailable}
	c := newDeliveryServer(t, uc)
	_, err := c.DeliverMessage(t.Context(), deliverReq(workerToken, &corev1.DeliverMessageRequest{OrgId: "nope", MessageId: delivMsg}))
	requireReason(t, err, reason.InvalidArgument)
	_, err = c.DeliverMessage(t.Context(), deliverReq(workerToken, &corev1.DeliverMessageRequest{OrgId: delivOrg, MessageId: "nope"}))
	requireReason(t, err, reason.InvalidArgument)
	assert.Empty(t, uc.got)
	_, err = c.DeliverMessage(t.Context(), deliverReq(workerToken, &corev1.DeliverMessageRequest{OrgId: delivOrg, MessageId: delivMsg}))
	requireReason(t, err, reason.Unavailable)
}

func TestDeliveryHandlerRequiresServicePrincipal(t *testing.T) {
	t.Parallel()
	uc := &fakeDeliverer{}
	h := rpc.NewDeliveryHandler(uc, nil)
	// A tenant principal in the context is not enough.
	ctx := rpc.WithPrincipal(t.Context(), model.Principal{OrgID: delivOrg, Scopes: model.AllScopes()})
	_, err := h.DeliverMessage(ctx, connect.NewRequest(&corev1.DeliverMessageRequest{OrgId: delivOrg, MessageId: delivMsg}))
	requireReason(t, err, reason.Unauthenticated)
	// Another platform service is authenticated but not allowed.
	other := rpc.WithServicePrincipal(t.Context(), rpc.ServicePrincipal{Name: "concord-other"})
	_, err = h.DeliverMessage(other, connect.NewRequest(&corev1.DeliverMessageRequest{OrgId: delivOrg, MessageId: delivMsg}))
	requireReason(t, err, reason.UnauthorizedScope)
	assert.Empty(t, uc.got)
}

func TestServiceTokenForTheWorker(t *testing.T) {
	t.Parallel()
	_, err := rpc.NewServiceToken(rpc.WorkerService, "short")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = rpc.NewServiceToken("", workerToken)
	require.ErrorIs(t, err, model.ErrInvalid)
	a, err := rpc.NewServiceToken(rpc.WorkerService, workerToken)
	require.NoError(t, err)
	p, err := a.AuthenticateService(t.Context(), workerToken)
	require.NoError(t, err)
	assert.Equal(t, rpc.WorkerService, p.Name)
	for _, bad := range []string{"", workerToken + "x", workerToken[:32]} {
		_, err = a.AuthenticateService(t.Context(), bad)
		require.ErrorIs(t, err, model.ErrUnauthenticated)
	}

	got, err := rpc.RequireServicePrincipal(rpc.WithServicePrincipal(t.Context(), rpc.ServicePrincipal{Name: rpc.WorkerService}))
	require.NoError(t, err)
	assert.Equal(t, rpc.WorkerService, got.Name)
	_, err = rpc.RequireServicePrincipal(t.Context())
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestMountDeliveryRequiresServiceAuth(t *testing.T) {
	t.Parallel()
	err := rpc.Mount(http.NewServeMux(), rpc.Services{
		Authenticator: identStubAuth{}, Delivery: rpc.NewDeliveryHandler(&fakeDeliverer{}, nil),
	})
	require.Error(t, err)
}
