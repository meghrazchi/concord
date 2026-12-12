package corerpc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/edgecert"
	"github.com/meghrazchi/concord/internal/edgecert/corerpc"
)

const edgeToken = "test-edge-token-for-the-core-client-test"

// fakeCore is a CertificateService that records what it was sent.
type fakeCore struct {
	corev1connect.UnimplementedCertificateServiceHandler
	authorization string
	missing       bool
	outcome       corev1.IssuanceOutcome
	completed     *corev1.CompleteCertificateIssuanceRequest
	failed        *corev1.FailCertificateIssuanceRequest
	workLimit     int32
}

func (f *fakeCore) AuthorizeCertificateHost(_ context.Context, req *connect.Request[corev1.AuthorizeCertificateHostRequest]) (*connect.Response[corev1.AuthorizeCertificateHostResponse], error) {
	f.authorization = req.Header().Get("Authorization")
	if req.Msg.GetHost() == "links.acme.example" {
		return connect.NewResponse(&corev1.AuthorizeCertificateHostResponse{Allowed: true}), nil
	}
	return connect.NewResponse(&corev1.AuthorizeCertificateHostResponse{Refusal: corev1.CertificateRefusal_CERTIFICATE_REFUSAL_CNAME_NOT_VERIFIED}), nil
}

func (f *fakeCore) GetCertificate(context.Context, *connect.Request[corev1.GetCertificateRequest]) (*connect.Response[corev1.GetCertificateResponse], error) {
	if f.missing {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	return connect.NewResponse(&corev1.GetCertificateResponse{
		ChainPem: "chain", PrivateKeyPem: "key", NotAfter: timestamppb.New(time.Unix(1_900_000_000, 0)),
	}), nil
}

func (f *fakeCore) BeginCertificateIssuance(context.Context, *connect.Request[corev1.BeginCertificateIssuanceRequest]) (*connect.Response[corev1.BeginCertificateIssuanceResponse], error) {
	return connect.NewResponse(&corev1.BeginCertificateIssuanceResponse{Outcome: f.outcome, LeaseId: "lease-1"}), nil
}

func (f *fakeCore) CompleteCertificateIssuance(_ context.Context, req *connect.Request[corev1.CompleteCertificateIssuanceRequest]) (*connect.Response[corev1.CompleteCertificateIssuanceResponse], error) {
	f.completed = req.Msg
	return connect.NewResponse(&corev1.CompleteCertificateIssuanceResponse{}), nil
}

func (f *fakeCore) FailCertificateIssuance(_ context.Context, req *connect.Request[corev1.FailCertificateIssuanceRequest]) (*connect.Response[corev1.FailCertificateIssuanceResponse], error) {
	f.failed = req.Msg
	return connect.NewResponse(&corev1.FailCertificateIssuanceResponse{}), nil
}

func (f *fakeCore) ListCertificateWork(_ context.Context, req *connect.Request[corev1.ListCertificateWorkRequest]) (*connect.Response[corev1.ListCertificateWorkResponse], error) {
	f.workLimit = req.Msg.GetLimit()
	return connect.NewResponse(&corev1.ListCertificateWorkResponse{Work: []*corev1.CertificateWork{
		{Host: "links.acme.example", NotAfter: timestamppb.New(time.Unix(1_800_000_000, 0))},
		{Host: "mta-sts.acme.example"},
	}}), nil
}

func newClient(t *testing.T, core *fakeCore) *corerpc.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewCertificateServiceHandler(core))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client, err := corerpc.New(server.Client(), server.URL, edgeToken)
	require.NoError(t, err)
	return client
}

func TestNewRequiresEverySetting(t *testing.T) {
	t.Parallel()
	for name, args := range map[string]struct {
		client connect.HTTPClient
		url    string
		token  string
	}{
		"no client":   {nil, "http://core", edgeToken},
		"no url":      {&http.Client{}, "", edgeToken},
		"short token": {&http.Client{}, "http://core", "short"},
	} {
		_, err := corerpc.New(args.client, args.url, args.token)
		require.Error(t, err, name)
	}
}

func TestAuthorizeSendsTheTokenAndNamesTheRefusal(t *testing.T) {
	t.Parallel()
	core := &fakeCore{}
	client := newClient(t, core)

	allowed, err := client.Authorize(t.Context(), "links.acme.example")
	require.NoError(t, err)
	assert.Equal(t, edgecert.Decision{Allowed: true}, allowed)
	assert.Equal(t, "Bearer "+edgeToken, core.authorization)

	refused, err := client.Authorize(t.Context(), "links.other.example")
	require.NoError(t, err)
	assert.Equal(t, edgecert.Decision{Refusal: "cname_not_verified"}, refused)
}

func TestGetMapsNotFoundToNoCertificate(t *testing.T) {
	t.Parallel()
	core := &fakeCore{}
	client := newClient(t, core)

	bundle, err := client.Get(t.Context(), "links.acme.example")
	require.NoError(t, err)
	assert.Equal(t, edgecert.Bundle{ChainPEM: "chain", KeyPEM: "key", NotAfter: time.Unix(1_900_000_000, 0).UTC()}, bundle)

	core.missing = true
	_, err = client.Get(t.Context(), "links.acme.example")
	require.ErrorIs(t, err, edgecert.ErrNoCertificate)
}

func TestBeginMapsOutcomes(t *testing.T) {
	t.Parallel()
	core := &fakeCore{outcome: corev1.IssuanceOutcome_ISSUANCE_OUTCOME_GRANTED}
	client := newClient(t, core)

	grant, err := client.Begin(t.Context(), "links.acme.example")
	require.NoError(t, err)
	assert.Equal(t, edgecert.Grant{Outcome: edgecert.OutcomeGranted, LeaseID: "lease-1"}, grant)

	core.outcome = corev1.IssuanceOutcome_ISSUANCE_OUTCOME_UNSPECIFIED
	_, err = client.Begin(t.Context(), "links.acme.example")
	require.ErrorContains(t, err, "unknown outcome")
}

func TestCompleteFailAndWork(t *testing.T) {
	t.Parallel()
	core := &fakeCore{}
	client := newClient(t, core)

	require.NoError(t, client.Complete(t.Context(), "links.acme.example", "lease-1", edgecert.Bundle{ChainPEM: "chain", KeyPEM: "key"}))
	assert.Equal(t, "lease-1", core.completed.GetLeaseId())
	assert.Equal(t, "key", core.completed.GetPrivateKeyPem())

	require.NoError(t, client.Fail(t.Context(), "links.acme.example", "lease-1", edgecert.FailureACMERateLimited))
	assert.Equal(t, corev1.IssuanceFailure_ISSUANCE_FAILURE_ACME_RATE_LIMITED, core.failed.GetFailure())

	work, err := client.Work(t.Context(), 1000)
	require.NoError(t, err)
	assert.Equal(t, int32(100), core.workLimit, "the limit is capped")
	require.Len(t, work, 2)
	assert.Equal(t, time.Unix(1_800_000_000, 0).UTC(), work[0].NotAfter)
	assert.True(t, work[1].NotAfter.IsZero(), "no certificate yet")
}

func TestCallsSurfaceTransportErrors(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	client, err := corerpc.New(server.Client(), url, edgeToken)
	require.NoError(t, err)
	server.Close()

	ctx := t.Context()
	_, err = client.Authorize(ctx, "links.acme.example")
	require.Error(t, err)
	_, err = client.Get(ctx, "links.acme.example")
	require.Error(t, err)
	_, err = client.Begin(ctx, "links.acme.example")
	require.Error(t, err)
	require.Error(t, client.Complete(ctx, "h", "l", edgecert.Bundle{}))
	require.Error(t, client.Fail(ctx, "h", "l", edgecert.FailureOther))
	_, err = client.Work(ctx, 1)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), edgeToken, "the token never appears in an error")
}
