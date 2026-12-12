// Package edgecert is the edge's side of per-customer-domain TLS
// certificates (ADR-022 addendum "Per-domain certificates"). The edge role of
// concord-api serves TLS for customer hosts (mta-sts., links., autoconfig.
// and autodiscover.<domain>) that CNAME to the platform. It never decides on
// its own which host may have a certificate: every handshake, every order
// and every HTTP-01 challenge goes through the Mail Core's decision
// (Core.Authorize), and the core stores the certificates encrypted. This
// package holds no private key at rest: keys live in memory while served.
//
// The ACME client (Issuer) and the core (Core) are ports, so the CA, the
// protocol library and the transport are replaceable; the drivers are
// edgecert/acmeissuer and edgecert/corerpc.
package edgecert

import (
	"context"
	"errors"
	"time"
)

// Errors a Core or an Issuer reports.
var (
	// ErrNoCertificate is returned by Core.Get for a host with no usable
	// certificate, and for a host the core refuses (the same answer).
	ErrNoCertificate = errors.New("edgecert: no certificate")
)

// Bundle is a certificate chain and its private key. The key is never
// logged; String is deliberately not implemented.
type Bundle struct {
	// ChainPEM is the chain, leaf first.
	ChainPEM string
	// KeyPEM is the PKCS#8 private key.
	KeyPEM string
	// NotAfter is the leaf's expiry.
	NotAfter time.Time
}

// Decision is the core's answer to "may the edge serve this host?".
type Decision struct {
	// Allowed is true when the host may have and serve a certificate.
	Allowed bool
	// Refusal is the fixed reason when not allowed (never tenant data).
	Refusal string
}

// Outcome is the core's answer to a request to order a certificate.
type Outcome string

// Outcomes of Core.Begin.
const (
	OutcomeGranted       Outcome = "granted"
	OutcomeNotAuthorized Outcome = "not_authorized"
	OutcomeLeaseHeld     Outcome = "lease_held"
	OutcomeBackoff       Outcome = "backoff"
	OutcomeRateLimited   Outcome = "rate_limited"
	OutcomeNotNeeded     Outcome = "not_needed"
)

// Grant is the result of Core.Begin.
type Grant struct {
	// Outcome says whether the edge holds the lease.
	Outcome Outcome
	// LeaseID is the lease to present to Complete and Fail.
	LeaseID string
}

// Work is one host that needs an order.
type Work struct {
	// Host is the host.
	Host string
	// NotAfter is the current certificate's expiry, zero when there is none.
	NotAfter time.Time
}

// FailureClass classifies a failed order for the core's backoff.
type FailureClass string

// Failure classes (they map to the core's fixed classification).
const (
	FailureChallenge       FailureClass = "challenge_failed"
	FailureACMERateLimited FailureClass = "acme_rate_limited"
	FailureACMEUnavailable FailureClass = "acme_unavailable"
	FailureOther           FailureClass = "other"
)

// Core is the Mail Core's CertificateService, as the edge uses it.
type Core interface {
	// Authorize asks whether host may be served and ordered.
	Authorize(ctx context.Context, host string) (Decision, error)
	// Get returns the stored certificate of an authorized host, or
	// ErrNoCertificate.
	Get(ctx context.Context, host string) (Bundle, error)
	// Begin takes the issuance lease of host.
	Begin(ctx context.Context, host string) (Grant, error)
	// Complete stores an issued certificate under the lease.
	Complete(ctx context.Context, host, leaseID string, bundle Bundle) error
	// Fail reports a failed order and releases the lease.
	Fail(ctx context.Context, host, leaseID string, class FailureClass) error
	// Work lists the hosts that need an order.
	Work(ctx context.Context, limit int) ([]Work, error)
}

// IssueError is what an Issuer returns for a failed order.
type IssueError struct {
	// Class is the classification reported to the core.
	Class FailureClass
	// Err is the cause. It may carry ACME server text: log it only at debug
	// and never store it.
	Err error
}

// Error implements error.
func (e *IssueError) Error() string { return "edgecert: issue failed (" + string(e.Class) + ")" }

// Unwrap returns the cause.
func (e *IssueError) Unwrap() error { return e.Err }

// Issuer obtains a certificate for exactly one host from a CA.
type Issuer interface {
	// Obtain orders a certificate for host, answering the CA's HTTP-01
	// challenge through the edge's challenge handler, and returns the chain
	// and a fresh private key. Errors are *IssueError.
	Obtain(ctx context.Context, host string) (Bundle, error)
	// KeyAuthorization returns the HTTP-01 key authorization of token, the
	// body the challenge handler serves. It is derived from the ACME account
	// key alone, so every edge replica answers any replica's order.
	KeyAuthorization(token string) (string, error)
}
