// Package corerpc is the edgecert.Core driver that calls the Mail Core's
// CertificateService over ConnectRPC with the edge service token (ADR-013).
package corerpc

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/edgecert"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

// Client implements edgecert.Core.
type Client struct {
	rpc   corev1connect.CertificateServiceClient
	token string
}

var _ edgecert.Core = (*Client)(nil)

// New returns a Client for the core at baseURL. token is CONCORD_EDGE_TOKEN
// (never logged); httpClient should add the workload identity token.
func New(httpClient connect.HTTPClient, baseURL, token string) (*Client, error) {
	if httpClient == nil || baseURL == "" || len(token) < 32 {
		return nil, errors.New("corerpc: an HTTP client, the core URL and the edge token (32 bytes or more) are required")
	}
	return &Client{rpc: corev1connect.NewCertificateServiceClient(httpClient, baseURL), token: token}, nil
}

func request[T any](c *Client, msg *T) *connect.Request[T] {
	req := connect.NewRequest(msg)
	req.Header().Set(authn.AuthorizationHeader, "Bearer "+c.token)
	return req
}

var refusalNames = map[corev1.CertificateRefusal]string{
	corev1.CertificateRefusal_CERTIFICATE_REFUSAL_INVALID_HOST:          "invalid_host",
	corev1.CertificateRefusal_CERTIFICATE_REFUSAL_UNKNOWN_DOMAIN:        "unknown_domain",
	corev1.CertificateRefusal_CERTIFICATE_REFUSAL_ORGANIZATION_INACTIVE: "organization_inactive",
	corev1.CertificateRefusal_CERTIFICATE_REFUSAL_DOMAIN_INACTIVE:       "domain_inactive",
	corev1.CertificateRefusal_CERTIFICATE_REFUSAL_CNAME_NOT_VERIFIED:    "cname_not_verified",
	corev1.CertificateRefusal_CERTIFICATE_REFUSAL_PURPOSE_DISABLED:      "purpose_disabled",
	corev1.CertificateRefusal_CERTIFICATE_REFUSAL_AUTOMATION_DISABLED:   "automation_disabled",
}

// Authorize implements edgecert.Core.
func (c *Client) Authorize(ctx context.Context, host string) (edgecert.Decision, error) {
	res, err := c.rpc.AuthorizeCertificateHost(ctx, request(c, &corev1.AuthorizeCertificateHostRequest{Host: host}))
	if err != nil {
		return edgecert.Decision{}, fmt.Errorf("corerpc: authorize: %w", err)
	}
	return edgecert.Decision{Allowed: res.Msg.GetAllowed(), Refusal: refusalNames[res.Msg.GetRefusal()]}, nil
}

// Get implements edgecert.Core.
func (c *Client) Get(ctx context.Context, host string) (edgecert.Bundle, error) {
	res, err := c.rpc.GetCertificate(ctx, request(c, &corev1.GetCertificateRequest{Host: host}))
	if connect.CodeOf(err) == connect.CodeNotFound {
		return edgecert.Bundle{}, edgecert.ErrNoCertificate
	}
	if err != nil {
		return edgecert.Bundle{}, fmt.Errorf("corerpc: get: %w", err)
	}
	return edgecert.Bundle{
		ChainPEM: res.Msg.GetChainPem(), KeyPEM: res.Msg.GetPrivateKeyPem(), NotAfter: res.Msg.GetNotAfter().AsTime(),
	}, nil
}

var outcomes = map[corev1.IssuanceOutcome]edgecert.Outcome{
	corev1.IssuanceOutcome_ISSUANCE_OUTCOME_GRANTED:        edgecert.OutcomeGranted,
	corev1.IssuanceOutcome_ISSUANCE_OUTCOME_NOT_AUTHORIZED: edgecert.OutcomeNotAuthorized,
	corev1.IssuanceOutcome_ISSUANCE_OUTCOME_LEASE_HELD:     edgecert.OutcomeLeaseHeld,
	corev1.IssuanceOutcome_ISSUANCE_OUTCOME_BACKOFF:        edgecert.OutcomeBackoff,
	corev1.IssuanceOutcome_ISSUANCE_OUTCOME_RATE_LIMITED:   edgecert.OutcomeRateLimited,
	corev1.IssuanceOutcome_ISSUANCE_OUTCOME_NOT_NEEDED:     edgecert.OutcomeNotNeeded,
}

// Begin implements edgecert.Core.
func (c *Client) Begin(ctx context.Context, host string) (edgecert.Grant, error) {
	res, err := c.rpc.BeginCertificateIssuance(ctx, request(c, &corev1.BeginCertificateIssuanceRequest{Host: host}))
	if err != nil {
		return edgecert.Grant{}, fmt.Errorf("corerpc: begin: %w", err)
	}
	outcome, known := outcomes[res.Msg.GetOutcome()]
	if !known {
		return edgecert.Grant{}, errors.New("corerpc: begin: unknown outcome")
	}
	return edgecert.Grant{Outcome: outcome, LeaseID: res.Msg.GetLeaseId()}, nil
}

// Complete implements edgecert.Core.
func (c *Client) Complete(ctx context.Context, host, leaseID string, bundle edgecert.Bundle) error {
	_, err := c.rpc.CompleteCertificateIssuance(ctx, request(c, &corev1.CompleteCertificateIssuanceRequest{
		Host: host, LeaseId: leaseID, ChainPem: bundle.ChainPEM, PrivateKeyPem: bundle.KeyPEM,
	}))
	if err != nil {
		return fmt.Errorf("corerpc: complete: %w", err)
	}
	return nil
}

var failures = map[edgecert.FailureClass]corev1.IssuanceFailure{
	edgecert.FailureChallenge:       corev1.IssuanceFailure_ISSUANCE_FAILURE_CHALLENGE_FAILED,
	edgecert.FailureACMERateLimited: corev1.IssuanceFailure_ISSUANCE_FAILURE_ACME_RATE_LIMITED,
	edgecert.FailureACMEUnavailable: corev1.IssuanceFailure_ISSUANCE_FAILURE_ACME_UNAVAILABLE,
	edgecert.FailureOther:           corev1.IssuanceFailure_ISSUANCE_FAILURE_OTHER,
}

// Fail implements edgecert.Core.
func (c *Client) Fail(ctx context.Context, host, leaseID string, class edgecert.FailureClass) error {
	_, err := c.rpc.FailCertificateIssuance(ctx, request(c, &corev1.FailCertificateIssuanceRequest{
		Host: host, LeaseId: leaseID, Failure: failures[class],
	}))
	if err != nil {
		return fmt.Errorf("corerpc: fail: %w", err)
	}
	return nil
}

// Work implements edgecert.Core.
func (c *Client) Work(ctx context.Context, limit int) ([]edgecert.Work, error) {
	res, err := c.rpc.ListCertificateWork(ctx, request(c, &corev1.ListCertificateWorkRequest{Limit: int32(min(max(limit, 1), 100))}))
	if err != nil {
		return nil, fmt.Errorf("corerpc: work: %w", err)
	}
	out := make([]edgecert.Work, 0, len(res.Msg.GetWork()))
	for _, item := range res.Msg.GetWork() {
		work := edgecert.Work{Host: item.GetHost()}
		if item.GetNotAfter() != nil {
			work.NotAfter = item.GetNotAfter().AsTime()
		}
		out = append(out, work)
	}
	return out, nil
}
