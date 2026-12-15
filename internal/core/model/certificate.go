package model

import "time"

// CertificatePurpose is what a customer-domain host serves, and so which DNS
// record the platform needs verified before it issues the host a
// certificate.
type CertificatePurpose string

// Certificate purposes.
const (
	// CertificateMTASTS is mta-sts.<domain>, the MTA-STS policy host.
	CertificateMTASTS CertificatePurpose = "mta_sts"
	// CertificateTracking is links.<domain>, click and open tracking.
	CertificateTracking CertificatePurpose = "tracking"
	// CertificateClientConfig is autoconfig.<domain> and
	// autodiscover.<domain>, mail-client discovery.
	CertificateClientConfig CertificatePurpose = "client_config"
)

// Valid reports whether p is a known purpose.
func (p CertificatePurpose) Valid() bool {
	switch p {
	case CertificateMTASTS, CertificateTracking, CertificateClientConfig:
		return true
	default:
		return false
	}
}

// CertificateRefusal says why a host may not have a certificate. The empty
// value means the host is allowed.
type CertificateRefusal string

// Refusals of the issuance decision.
const (
	RefusalNone                 CertificateRefusal = ""
	RefusalInvalidHost          CertificateRefusal = "invalid_host"
	RefusalUnknownDomain        CertificateRefusal = "unknown_domain"
	RefusalOrganizationInactive CertificateRefusal = "organization_inactive"
	RefusalDomainInactive       CertificateRefusal = "domain_inactive"
	RefusalCNAMENotVerified     CertificateRefusal = "cname_not_verified"
	RefusalPurposeDisabled      CertificateRefusal = "purpose_disabled"
	RefusalAutomationDisabled   CertificateRefusal = "automation_disabled"
)

// CertificateDecision is the answer to "may the edge obtain and serve a
// certificate for this host?".
type CertificateDecision struct {
	// Allowed is true when every precondition holds.
	Allowed bool
	// Refusal says which precondition failed (RefusalNone when allowed).
	Refusal CertificateRefusal
	// Purpose is what the host serves (empty when refused).
	Purpose CertificatePurpose
	// OrgID and DomainID name the owner of an allowed host. They never leave
	// the core.
	OrgID    OrgID
	DomainID DomainID
}

// Certificate is the certificate state of one customer-domain host. The row
// exists while the host is wanted (its CNAME is verified); the certificate
// fields are empty until the first order succeeds.
type Certificate struct {
	// OrgID is the owning organization.
	OrgID OrgID
	// DomainID is the owning domain.
	DomainID DomainID
	// Host is the exact host name, lower-case without a trailing dot.
	Host string
	// Purpose says what the host serves.
	Purpose CertificatePurpose
	// ChainPEM is the certificate chain, leaf first (empty before the first
	// issuance).
	ChainPEM string
	// KeySealed is the private key, sealed with the ports.KeyManager under
	// CertificateKeyAAD (empty before the first issuance). It is never
	// logged.
	KeySealed []byte
	// NotBefore and NotAfter are the leaf's validity (zero before the first
	// issuance).
	NotBefore, NotAfter time.Time
	// IssuedAt is when the stored certificate was issued (zero before).
	IssuedAt time.Time
	// LeaseID and LeaseUntil are the issuance lease: one edge replica orders
	// at a time. LeaseUntil is zero when no lease was ever taken; an expired
	// lease is free.
	LeaseID    string
	LeaseUntil time.Time
	// Failures counts the failed orders since the last success.
	Failures int
	// NextAttemptAt is the earliest next order (zero: any time).
	NextAttemptAt time.Time
	// LastFailure is the fixed classification of the last failed order
	// (CertificateFailure values), never ACME or network text.
	LastFailure string
	// CreatedAt is when the host was first wanted.
	CreatedAt time.Time
}

// HasCertificate reports whether a certificate was issued.
func (c Certificate) HasCertificate() bool { return len(c.KeySealed) > 0 && !c.NotAfter.IsZero() }

// ValidAt reports whether the stored certificate is within its validity at
// now.
func (c Certificate) ValidAt(now time.Time) bool {
	return c.HasCertificate() && !now.Before(c.NotBefore) && now.Before(c.NotAfter)
}

// LeaseHeldAt reports whether an unexpired lease exists at now.
func (c Certificate) LeaseHeldAt(now time.Time) bool {
	return c.LeaseID != "" && now.Before(c.LeaseUntil)
}

// CertificateKeyAAD is the associated data that binds the sealed private key
// of a host to its organization and name: "concord/certificate/v1" NUL org_id
// NUL host. A row copied to another organization or host cannot be opened.
func CertificateKeyAAD(orgID OrgID, host string) []byte {
	aad := make([]byte, 0, 24+len(orgID)+1+len(host))
	aad = append(aad, "concord/certificate/v1\x00"...)
	aad = append(aad, orgID...)
	aad = append(aad, 0)
	return append(aad, host...)
}

// CertificateFailure is the fixed classification of a failed order.
type CertificateFailure string

// Failure classes.
const (
	FailureChallenge       CertificateFailure = "challenge_failed"
	FailureACMERateLimited CertificateFailure = "acme_rate_limited"
	FailureACMEUnavailable CertificateFailure = "acme_unavailable"
	FailureOther           CertificateFailure = "other"
)

// Valid reports whether f is a known class.
func (f CertificateFailure) Valid() bool {
	switch f {
	case FailureChallenge, FailureACMERateLimited, FailureACMEUnavailable, FailureOther:
		return true
	default:
		return false
	}
}

// IssuedCertificate is what a successful order stores.
type IssuedCertificate struct {
	// ChainPEM is the chain, leaf first.
	ChainPEM string
	// KeySealed is the sealed private key.
	KeySealed []byte
	// NotBefore and NotAfter are the leaf's validity.
	NotBefore, NotAfter time.Time
	// At is the issuance time.
	At time.Time
}

// CertificateFailureRecord is what a failed order stores.
type CertificateFailureRecord struct {
	// Failure is the classification.
	Failure CertificateFailure
	// NextAttemptAt is the earliest next order.
	NextAttemptAt time.Time
}

// CertificateWork is one host that needs an order, as listed across
// organizations.
type CertificateWork struct {
	// OrgID is the owner of the host.
	OrgID OrgID
	// Host is the host.
	Host string
	// NotAfter is the stored certificate's expiry (zero when there is none).
	NotAfter time.Time
}
