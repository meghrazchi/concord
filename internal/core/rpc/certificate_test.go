package rpc_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/certificate"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
)

type fakeCertificateService struct {
	decision model.CertificateDecision
	grant    certificate.Grant
	fetched  certificate.Fetched
	work     []model.CertificateWork
	err      error

	host, lease, chain, key string
	failure                 model.CertificateFailure
	limit                   int
}

func (f *fakeCertificateService) Authorize(_ context.Context, host string) (model.CertificateDecision, error) {
	f.host = host
	return f.decision, f.err
}

func (f *fakeCertificateService) Fetch(_ context.Context, host string) (certificate.Fetched, error) {
	f.host = host
	return f.fetched, f.err
}

func (f *fakeCertificateService) Begin(_ context.Context, host string) (certificate.Grant, error) {
	f.host = host
	return f.grant, f.err
}

func (f *fakeCertificateService) Complete(_ context.Context, host, lease, chain, key string) (time.Time, error) {
	f.host, f.lease, f.chain, f.key = host, lease, chain, key
	return f.fetched.NotAfter, f.err
}

func (f *fakeCertificateService) Fail(_ context.Context, host, lease string, failure model.CertificateFailure) (time.Time, error) {
	f.host, f.lease, f.failure = host, lease, failure
	return f.fetched.NotAfter, f.err
}

func (f *fakeCertificateService) Work(_ context.Context, limit int) ([]model.CertificateWork, error) {
	f.limit = limit
	return f.work, f.err
}

func certificateClient(t *testing.T, uc rpc.CertificateUseCases) corev1connect.CertificateServiceClient {
	t.Helper()
	edgeAuth, err := rpc.NewServiceToken(rpc.EdgeService, edgeToken)
	require.NoError(t, err)
	workerAuth, err := rpc.NewServiceToken(rpc.WorkerService, svcToken)
	require.NoError(t, err)
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator: tenantAuth{}, ServiceAuthenticator: workerAuth,
		DeliveryEvents:    rpc.NewDeliveryEventHandler(&fakeResults{}, nil),
		EdgeAuthenticator: edgeAuth, Certificate: rpc.NewCertificateHandler(uc, nil),
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return corev1connect.NewCertificateServiceClient(srv.Client(), srv.URL)
}

func TestCertificateService(t *testing.T) {
	t.Parallel()
	expiry := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	fake := &fakeCertificateService{
		decision: model.CertificateDecision{Allowed: true, Purpose: model.CertificateTracking},
		grant:    certificate.Grant{Outcome: certificate.OutcomeGranted, LeaseID: "lease-1", LeaseUntil: expiry},
		fetched:  certificate.Fetched{ChainPEM: "chain", KeyPEM: "key", NotAfter: expiry},
		work:     []model.CertificateWork{{Host: "links.acme.example"}, {Host: "mta-sts.acme.example", NotAfter: expiry}},
	}
	client := certificateClient(t, fake)
	ctx := t.Context()

	allowed, err := client.AuthorizeCertificateHost(ctx, withToken(&corev1.AuthorizeCertificateHostRequest{Host: "links.acme.example"}, edgeToken))
	require.NoError(t, err)
	assert.True(t, allowed.Msg.GetAllowed())
	assert.Equal(t, corev1.CertificatePurpose_CERTIFICATE_PURPOSE_TRACKING, allowed.Msg.GetPurpose())
	assert.Equal(t, "links.acme.example", fake.host)

	fake.decision = model.CertificateDecision{Refusal: model.RefusalCNAMENotVerified}
	refused, err := client.AuthorizeCertificateHost(ctx, withToken(&corev1.AuthorizeCertificateHostRequest{Host: "x"}, edgeToken))
	require.NoError(t, err)
	assert.False(t, refused.Msg.GetAllowed())
	assert.Equal(t, corev1.CertificateRefusal_CERTIFICATE_REFUSAL_CNAME_NOT_VERIFIED, refused.Msg.GetRefusal())

	got, err := client.GetCertificate(ctx, withToken(&corev1.GetCertificateRequest{Host: "h"}, edgeToken))
	require.NoError(t, err)
	assert.Equal(t, "chain", got.Msg.GetChainPem())
	assert.Equal(t, "key", got.Msg.GetPrivateKeyPem())
	assert.True(t, got.Msg.GetNotAfter().AsTime().Equal(expiry))

	begun, err := client.BeginCertificateIssuance(ctx, withToken(&corev1.BeginCertificateIssuanceRequest{Host: "h"}, edgeToken))
	require.NoError(t, err)
	assert.Equal(t, corev1.IssuanceOutcome_ISSUANCE_OUTCOME_GRANTED, begun.Msg.GetOutcome())
	assert.Equal(t, "lease-1", begun.Msg.GetLeaseId())

	_, err = client.CompleteCertificateIssuance(ctx, withToken(&corev1.CompleteCertificateIssuanceRequest{Host: "h", LeaseId: "lease-1", ChainPem: "c", PrivateKeyPem: "k"}, edgeToken))
	require.NoError(t, err)
	assert.Equal(t, []string{"h", "lease-1", "c", "k"}, []string{fake.host, fake.lease, fake.chain, fake.key})

	failed, err := client.FailCertificateIssuance(ctx, withToken(&corev1.FailCertificateIssuanceRequest{
		Host: "h", LeaseId: "lease-1", Failure: corev1.IssuanceFailure_ISSUANCE_FAILURE_ACME_RATE_LIMITED,
	}, edgeToken))
	require.NoError(t, err)
	assert.Equal(t, model.FailureACMERateLimited, fake.failure)
	assert.True(t, failed.Msg.GetNextAttempt().AsTime().Equal(expiry))

	_, err = client.FailCertificateIssuance(ctx, withToken(&corev1.FailCertificateIssuanceRequest{Host: "h", LeaseId: "l"}, edgeToken))
	require.NoError(t, err)
	assert.Equal(t, model.FailureOther, fake.failure, "an unspecified class counts as other")

	work, err := client.ListCertificateWork(ctx, withToken(&corev1.ListCertificateWorkRequest{}, edgeToken))
	require.NoError(t, err)
	assert.Equal(t, 50, fake.limit, "the default limit")
	require.Len(t, work.Msg.GetWork(), 2)
	assert.Nil(t, work.Msg.GetWork()[0].GetNotAfter())
	assert.True(t, work.Msg.GetWork()[1].GetNotAfter().AsTime().Equal(expiry))
	_, err = client.ListCertificateWork(ctx, withToken(&corev1.ListCertificateWorkRequest{Limit: 7}, edgeToken))
	require.NoError(t, err)
	assert.Equal(t, 7, fake.limit)
}

func TestCertificateServiceMapsErrors(t *testing.T) {
	t.Parallel()
	fake := &fakeCertificateService{}
	client := certificateClient(t, fake)
	ctx := t.Context()
	for err, code := range map[error]connect.Code{
		model.ErrNotFound: connect.CodeNotFound, model.ErrConflict: connect.CodeAlreadyExists,
		model.ErrInvalid: connect.CodeInvalidArgument, model.ErrUnavailable: connect.CodeUnavailable,
	} {
		fake.err = err
		_, callErr := client.AuthorizeCertificateHost(ctx, withToken(&corev1.AuthorizeCertificateHostRequest{Host: "h"}, edgeToken))
		assert.Equal(t, code, connect.CodeOf(callErr))
		_, callErr = client.GetCertificate(ctx, withToken(&corev1.GetCertificateRequest{Host: "h"}, edgeToken))
		assert.Equal(t, code, connect.CodeOf(callErr))
		_, callErr = client.BeginCertificateIssuance(ctx, withToken(&corev1.BeginCertificateIssuanceRequest{Host: "h"}, edgeToken))
		assert.Equal(t, code, connect.CodeOf(callErr))
		_, callErr = client.CompleteCertificateIssuance(ctx, withToken(&corev1.CompleteCertificateIssuanceRequest{Host: "h"}, edgeToken))
		assert.Equal(t, code, connect.CodeOf(callErr))
		_, callErr = client.FailCertificateIssuance(ctx, withToken(&corev1.FailCertificateIssuanceRequest{Host: "h"}, edgeToken))
		assert.Equal(t, code, connect.CodeOf(callErr))
		_, callErr = client.ListCertificateWork(ctx, withToken(&corev1.ListCertificateWorkRequest{}, edgeToken))
		assert.Equal(t, code, connect.CodeOf(callErr))
	}
	fake.err = errors.New("anything else")
	_, callErr := client.GetCertificate(ctx, withToken(&corev1.GetCertificateRequest{Host: "h"}, edgeToken))
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(callErr))
}

// Only the edge token reaches CertificateService: no token, a tenant key and
// the worker token are refused.
func TestCertificateServiceAuthentication(t *testing.T) {
	t.Parallel()
	fake := &fakeCertificateService{}
	client := certificateClient(t, fake)
	for name, token := range map[string]string{"none": "", "tenant key": "concord_live_abc_def", "worker token": svcToken, "wrong": "x"} {
		_, err := client.GetCertificate(t.Context(), withToken(&corev1.GetCertificateRequest{Host: "h"}, token))
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
		_, err = client.AuthorizeCertificateHost(t.Context(), withToken(&corev1.AuthorizeCertificateHostRequest{Host: "h"}, token))
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
	}
	assert.Empty(t, fake.host, "no use case ran")
}
