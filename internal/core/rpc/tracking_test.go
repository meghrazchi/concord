package rpc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/tracking"
)

type fakeTracking struct {
	got tracking.Request
	url string
	err error
}

func (f *fakeTracking) Click(_ context.Context, req tracking.Request) (string, error) {
	f.got = req
	return f.url, f.err
}

func (f *fakeTracking) Open(_ context.Context, req tracking.Request) error {
	f.got = req
	return f.err
}

func trackingEdgeClient(t *testing.T, track rpc.TrackingUseCases) corev1connect.EdgeServiceClient {
	t.Helper()
	edgeAuth, err := rpc.NewServiceToken(rpc.EdgeService, edgeToken)
	require.NoError(t, err)
	workerAuth, err := rpc.NewServiceToken(rpc.WorkerService, svcToken)
	require.NoError(t, err)
	handler := rpc.NewEdgeHandler(nil, nil, nil, nil)
	if track != nil {
		handler.WithTracking(track)
	}
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator: tenantAuth{}, ServiceAuthenticator: workerAuth,
		DeliveryEvents:    rpc.NewDeliveryEventHandler(&fakeResults{}, nil),
		EdgeAuthenticator: edgeAuth, Edge: handler,
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return corev1connect.NewEdgeServiceClient(srv.Client(), srv.URL)
}

func TestEdgeRecordsClicksAndOpens(t *testing.T) {
	t.Parallel()
	track := &fakeTracking{url: "https://acme.com/pricing"}
	client := trackingEdgeClient(t, track)
	ctx := t.Context()
	request := &corev1.TrackingRequest{Token: "tok", Host: "links.acme.com", UserAgent: "Mozilla/5.0", DeclaredPrefetch: true}

	click, err := client.RecordClick(ctx, withToken(&corev1.RecordClickRequest{Request: request}, edgeToken))
	require.NoError(t, err)
	assert.Equal(t, "https://acme.com/pricing", click.Msg.GetUrl())
	assert.Equal(t, tracking.Request{Token: "tok", Host: "links.acme.com", UserAgent: "Mozilla/5.0", DeclaredPrefetch: true}, track.got)

	track.got = tracking.Request{}
	_, err = client.RecordOpen(ctx, withToken(&corev1.RecordOpenRequest{Request: request}, edgeToken))
	require.NoError(t, err)
	assert.Equal(t, "tok", track.got.Token)

	track.err = model.ErrNotFound
	_, err = client.RecordClick(ctx, withToken(&corev1.RecordClickRequest{Request: request}, edgeToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "an invalid token is a neutral not found")
	_, err = client.RecordOpen(ctx, withToken(&corev1.RecordOpenRequest{Request: request}, edgeToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func TestEdgeTrackingIsOnlyForTheEdge(t *testing.T) {
	t.Parallel()
	track := &fakeTracking{url: "https://acme.com/"}
	client := trackingEdgeClient(t, track)
	ctx := t.Context()
	for name, token := range map[string]string{"none": "", "worker token": svcToken, "wrong": "x"} {
		_, err := client.RecordClick(ctx, withToken(&corev1.RecordClickRequest{Request: &corev1.TrackingRequest{Token: "tok"}}, token))
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
		_, err = client.RecordOpen(ctx, withToken(&corev1.RecordOpenRequest{Request: &corev1.TrackingRequest{Token: "tok"}}, token))
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
	}
	assert.Empty(t, track.got.Token, "refused calls reach no use case")
}

func TestEdgeTrackingNotConfiguredIsNotFound(t *testing.T) {
	t.Parallel()
	client := trackingEdgeClient(t, nil)
	_, err := client.RecordClick(t.Context(), withToken(&corev1.RecordClickRequest{Request: &corev1.TrackingRequest{Token: "tok"}}, edgeToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = client.RecordOpen(t.Context(), withToken(&corev1.RecordOpenRequest{Request: &corev1.TrackingRequest{Token: "tok"}}, edgeToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

type fakeCertificates struct {
	name, service, requestID string
	ready                    bool
	err                      error
}

func (f *fakeCertificates) SetTrackingCertificate(_ context.Context, name string, ready bool, service, requestID string) (model.Domain, error) {
	f.name, f.ready, f.service, f.requestID = name, ready, service, requestID
	return model.Domain{Name: name, TrackingCertificateReady: ready}, f.err
}

func trackingAdminClient(t *testing.T, certificates rpc.TrackingCertificateUseCases) corev1connect.AdminServiceClient {
	t.Helper()
	admin, err := rpc.NewServiceToken(rpc.AdminService, adminToken)
	require.NoError(t, err)
	handler := rpc.NewAdminHandler(nil, nil)
	if certificates != nil {
		handler.WithTrackingCertificates(certificates)
	}
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{Authenticator: tenantAuth{}, AdminAuthenticator: admin, Admin: handler}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return corev1connect.NewAdminServiceClient(srv.Client(), srv.URL)
}

func TestAdminSetsTheTrackingCertificate(t *testing.T) {
	t.Parallel()
	certificates := &fakeCertificates{}
	client := trackingAdminClient(t, certificates)
	ctx := t.Context()

	res, err := client.SetDomainTrackingCertificate(ctx, withToken(&corev1.SetDomainTrackingCertificateRequest{Domain: "acme.com", Ready: true, RequestId: "req_1"}, adminToken))
	require.NoError(t, err)
	assert.True(t, res.Msg.GetDomain().GetTrackingCertificateReady())
	assert.Equal(t, "acme.com", certificates.name)
	assert.Equal(t, rpc.AdminService, certificates.service, "the audit names the staff service")
	assert.Equal(t, "req_1", certificates.requestID)

	for name, token := range map[string]string{"none": "", "edge token": edgeToken} {
		_, err = client.SetDomainTrackingCertificate(ctx, withToken(&corev1.SetDomainTrackingCertificateRequest{Domain: "acme.com"}, token))
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
	}

	certificates.err = model.ErrNotFound
	_, err = client.SetDomainTrackingCertificate(ctx, withToken(&corev1.SetDomainTrackingCertificateRequest{Domain: "nope.com"}, adminToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func TestAdminTrackingCertificateNotConfiguredIsNotFound(t *testing.T) {
	t.Parallel()
	client := trackingAdminClient(t, nil)
	_, err := client.SetDomainTrackingCertificate(t.Context(), withToken(&corev1.SetDomainTrackingCertificateRequest{Domain: "acme.com"}, adminToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}
