package rpc

import (
	"context"
	"log/slog"
	"time"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/certificate"
	"github.com/meghrazchi/concord/internal/core/model"
)

// CertificateReadMaxBytes bounds a CertificateService request: a certificate
// chain and its key are the largest payload.
const CertificateReadMaxBytes = 128 << 10

// CertificateUseCases is what the CertificateService handler needs
// (implemented by *certificate.Service).
type CertificateUseCases interface {
	// Authorize decides whether a host may have a certificate and removes
	// the certificate of a refused one.
	Authorize(ctx context.Context, host string) (model.CertificateDecision, error)
	// Fetch returns the certificate and key of an authorized host.
	Fetch(ctx context.Context, host string) (certificate.Fetched, error)
	// Begin takes the issuance lease.
	Begin(ctx context.Context, host string) (certificate.Grant, error)
	// Complete validates and stores an issued certificate.
	Complete(ctx context.Context, host, leaseID, chainPEM, keyPEM string) (time.Time, error)
	// Fail records a failed order.
	Fail(ctx context.Context, host, leaseID string, failure model.CertificateFailure) (time.Time, error)
	// Work lists the hosts that need an order.
	Work(ctx context.Context, limit int) ([]model.CertificateWork, error)
}

// CertificateHandler implements corev1connect.CertificateServiceHandler. It
// is mounted behind the service interceptor over the edge authenticator,
// never the tenant one.
type CertificateHandler struct {
	uc  CertificateUseCases
	log *slog.Logger
}

var _ corev1connect.CertificateServiceHandler = (*CertificateHandler)(nil)

// NewCertificateHandler returns the CertificateService handler; log may be
// nil.
func NewCertificateHandler(uc CertificateUseCases, log *slog.Logger) *CertificateHandler {
	return &CertificateHandler{uc: uc, log: orDiscard(log)}
}

var certificateRefusals = map[model.CertificateRefusal]corev1.CertificateRefusal{
	model.RefusalNone:                 corev1.CertificateRefusal_CERTIFICATE_REFUSAL_UNSPECIFIED,
	model.RefusalInvalidHost:          corev1.CertificateRefusal_CERTIFICATE_REFUSAL_INVALID_HOST,
	model.RefusalUnknownDomain:        corev1.CertificateRefusal_CERTIFICATE_REFUSAL_UNKNOWN_DOMAIN,
	model.RefusalOrganizationInactive: corev1.CertificateRefusal_CERTIFICATE_REFUSAL_ORGANIZATION_INACTIVE,
	model.RefusalDomainInactive:       corev1.CertificateRefusal_CERTIFICATE_REFUSAL_DOMAIN_INACTIVE,
	model.RefusalCNAMENotVerified:     corev1.CertificateRefusal_CERTIFICATE_REFUSAL_CNAME_NOT_VERIFIED,
	model.RefusalPurposeDisabled:      corev1.CertificateRefusal_CERTIFICATE_REFUSAL_PURPOSE_DISABLED,
	model.RefusalAutomationDisabled:   corev1.CertificateRefusal_CERTIFICATE_REFUSAL_AUTOMATION_DISABLED,
}

var certificatePurposes = map[model.CertificatePurpose]corev1.CertificatePurpose{
	model.CertificateMTASTS:       corev1.CertificatePurpose_CERTIFICATE_PURPOSE_MTA_STS,
	model.CertificateTracking:     corev1.CertificatePurpose_CERTIFICATE_PURPOSE_TRACKING,
	model.CertificateClientConfig: corev1.CertificatePurpose_CERTIFICATE_PURPOSE_CLIENT_CONFIG,
}

var issuanceOutcomes = map[certificate.Outcome]corev1.IssuanceOutcome{
	certificate.OutcomeGranted:       corev1.IssuanceOutcome_ISSUANCE_OUTCOME_GRANTED,
	certificate.OutcomeNotAuthorized: corev1.IssuanceOutcome_ISSUANCE_OUTCOME_NOT_AUTHORIZED,
	certificate.OutcomeLeaseHeld:     corev1.IssuanceOutcome_ISSUANCE_OUTCOME_LEASE_HELD,
	certificate.OutcomeBackoff:       corev1.IssuanceOutcome_ISSUANCE_OUTCOME_BACKOFF,
	certificate.OutcomeRateLimited:   corev1.IssuanceOutcome_ISSUANCE_OUTCOME_RATE_LIMITED,
	certificate.OutcomeNotNeeded:     corev1.IssuanceOutcome_ISSUANCE_OUTCOME_NOT_NEEDED,
}

var issuanceFailures = map[corev1.IssuanceFailure]model.CertificateFailure{
	corev1.IssuanceFailure_ISSUANCE_FAILURE_CHALLENGE_FAILED:  model.FailureChallenge,
	corev1.IssuanceFailure_ISSUANCE_FAILURE_ACME_RATE_LIMITED: model.FailureACMERateLimited,
	corev1.IssuanceFailure_ISSUANCE_FAILURE_ACME_UNAVAILABLE:  model.FailureACMEUnavailable,
	corev1.IssuanceFailure_ISSUANCE_FAILURE_OTHER:             model.FailureOther,
	corev1.IssuanceFailure_ISSUANCE_FAILURE_UNSPECIFIED:       model.FailureOther,
}

// AuthorizeCertificateHost answers the issuance decision.
func (h *CertificateHandler) AuthorizeCertificateHost(ctx context.Context, req *connect.Request[corev1.AuthorizeCertificateHostRequest]) (*connect.Response[corev1.AuthorizeCertificateHostResponse], error) {
	const proc = corev1connect.CertificateServiceAuthorizeCertificateHostProcedure
	if err := requireEdge(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	decision, err := h.uc.Authorize(ctx, req.Msg.GetHost())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.AuthorizeCertificateHostResponse{
		Allowed: decision.Allowed, Refusal: certificateRefusals[decision.Refusal], Purpose: certificatePurposes[decision.Purpose],
	}), nil
}

// GetCertificate returns the stored certificate and key of an authorized
// host.
func (h *CertificateHandler) GetCertificate(ctx context.Context, req *connect.Request[corev1.GetCertificateRequest]) (*connect.Response[corev1.GetCertificateResponse], error) {
	const proc = corev1connect.CertificateServiceGetCertificateProcedure
	if err := requireEdge(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	got, err := h.uc.Fetch(ctx, req.Msg.GetHost())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetCertificateResponse{
		ChainPem: got.ChainPEM, PrivateKeyPem: got.KeyPEM, NotAfter: identTimestamp(got.NotAfter),
	}), nil
}

// BeginCertificateIssuance takes the issuance lease of a host.
func (h *CertificateHandler) BeginCertificateIssuance(ctx context.Context, req *connect.Request[corev1.BeginCertificateIssuanceRequest]) (*connect.Response[corev1.BeginCertificateIssuanceResponse], error) {
	const proc = corev1connect.CertificateServiceBeginCertificateIssuanceProcedure
	if err := requireEdge(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	grant, err := h.uc.Begin(ctx, req.Msg.GetHost())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.BeginCertificateIssuanceResponse{
		Outcome: issuanceOutcomes[grant.Outcome], LeaseId: grant.LeaseID, RetryAfter: identTimestamp(grant.RetryAfter),
		Refusal: certificateRefusals[grant.Refusal], LeaseUntil: identTimestamp(grant.LeaseUntil),
	}), nil
}

// CompleteCertificateIssuance validates and stores an issued certificate.
func (h *CertificateHandler) CompleteCertificateIssuance(ctx context.Context, req *connect.Request[corev1.CompleteCertificateIssuanceRequest]) (*connect.Response[corev1.CompleteCertificateIssuanceResponse], error) {
	const proc = corev1connect.CertificateServiceCompleteCertificateIssuanceProcedure
	if err := requireEdge(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	notAfter, err := h.uc.Complete(ctx, req.Msg.GetHost(), req.Msg.GetLeaseId(), req.Msg.GetChainPem(), req.Msg.GetPrivateKeyPem())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CompleteCertificateIssuanceResponse{NotAfter: identTimestamp(notAfter)}), nil
}

// FailCertificateIssuance records a failed order.
func (h *CertificateHandler) FailCertificateIssuance(ctx context.Context, req *connect.Request[corev1.FailCertificateIssuanceRequest]) (*connect.Response[corev1.FailCertificateIssuanceResponse], error) {
	const proc = corev1connect.CertificateServiceFailCertificateIssuanceProcedure
	if err := requireEdge(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	next, err := h.uc.Fail(ctx, req.Msg.GetHost(), req.Msg.GetLeaseId(), issuanceFailures[req.Msg.GetFailure()])
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.FailCertificateIssuanceResponse{NextAttempt: identTimestamp(next)}), nil
}

// defaultWorkLimit is the work list length when the request names none.
const defaultWorkLimit = 50

// ListCertificateWork lists the hosts that need an order.
func (h *CertificateHandler) ListCertificateWork(ctx context.Context, req *connect.Request[corev1.ListCertificateWorkRequest]) (*connect.Response[corev1.ListCertificateWorkResponse], error) {
	const proc = corev1connect.CertificateServiceListCertificateWorkProcedure
	if err := requireEdge(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	limit := int(req.Msg.GetLimit())
	if limit <= 0 {
		limit = defaultWorkLimit
	}
	work, err := h.uc.Work(ctx, limit)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.CertificateWork, len(work))
	for i := range work {
		out[i] = &corev1.CertificateWork{Host: work[i].Host, NotAfter: identTimestamp(work[i].NotAfter)}
	}
	return connect.NewResponse(&corev1.ListCertificateWorkResponse{Work: out}), nil
}
