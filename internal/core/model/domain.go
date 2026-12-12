package model

import "time"

// DomainStatus is the lifecycle state of a sending domain.
type DomainStatus string

// Domain states (PLAN.md §3 domains.status).
const (
	DomainPending     DomainStatus = "pending"
	DomainActive      DomainStatus = "active"
	DomainDegradedDNS DomainStatus = "degraded_dns"
	DomainPaused      DomainStatus = "paused"
	DomainSuspended   DomainStatus = "suspended"
)

// Valid reports whether s is a known status.
func (s DomainStatus) Valid() bool {
	switch s {
	case DomainPending, DomainActive, DomainDegradedDNS, DomainPaused, DomainSuspended:
		return true
	default:
		return false
	}
}

// CanSend reports whether mail may be sent from a domain in this status.
// A degraded_dns domain may still send unless the policy finds a failing
// record that breaks authentication (policy.DomainGate).
func (s DomainStatus) CanSend() bool { return s == DomainActive || s == DomainDegradedDNS }

// Reconciled reports whether the DNS reconciler checks domains in this
// status on a schedule (pending, active and degraded_dns). Paused and
// suspended domains are left alone.
func (s DomainStatus) Reconciled() bool {
	return s == DomainPending || s == DomainActive || s == DomainDegradedDNS
}

// Domain is a sending domain owned by one organization. Names are globally
// unique across organizations.
type Domain struct {
	// ID is the domain ID.
	ID DomainID
	// OrgID is the owning organization.
	OrgID OrgID
	// Name is the lower-case A-label FQDN without trailing dot.
	Name string
	// Status is the lifecycle state.
	Status DomainStatus
	// VerifyToken is the ownership-verification token published in DNS.
	VerifyToken string
	// DKIMSelector is the base selector of the domain's first DKIM key set
	// (the one generated with the domain). Rotation adds key sets with new
	// selectors (DKIMKey.Selector); the keys, not this field, say which set
	// signs.
	DKIMSelector string
	// DKIMMode is where the domain's DKIM records are published (the empty
	// value reads as direct, see DKIMMode.Effective).
	DKIMMode DKIMMode
	// TrackingEnabled is whether the customer turned click and open tracking
	// on for the domain (off by default). It can only be turned on once
	// links.<domain> is verified and TrackingCertificateReady is set.
	TrackingEnabled bool
	// TrackingCertificateReady is whether a certificate for links.<domain>
	// is installed. With CONCORD_EDGE_CERTIFICATES the certificate
	// automation owns it (set on issuing, cleared on removal); without it
	// platform staff set it (concordctl) as an override. A customer cannot.
	TrackingCertificateReady bool
	// BIMILogoURL is the HTTPS URL of the domain's BIMI logo (SVG Tiny PS),
	// empty when the customer set none. The core never fetches it.
	BIMILogoURL string
	// BIMICertificateURL is the HTTPS URL of the VMC or CMC certificate of
	// the BIMI logo, empty when none is set. It is only set together with
	// BIMILogoURL.
	BIMICertificateURL string
	// CreatedAt is the creation time.
	CreatedAt time.Time
	// VerifiedAt is when the domain first became active (zero before).
	VerifiedAt time.Time
	// NextCheckAt is when the DNS reconciler checks the domain next; zero
	// means as soon as possible. While a reconciler holds the domain it is
	// the end of that claim's lease.
	NextCheckAt time.Time
	// LastCheckedAt is the time of the last scheduled check (zero before).
	LastCheckedAt time.Time
	// CheckFailures counts the consecutive scheduled checks that did not find
	// every required record verified (0 after a clean check).
	CheckFailures int
}

// DomainCheckSchedule is the outcome of one scheduled check, written by
// ports.DomainStore.ScheduleDomainCheck.
type DomainCheckSchedule struct {
	// Claim is the NextCheckAt that the claim set (its lease end). The
	// schedule is written only while it still holds, so a reconciler whose
	// lease ran out cannot overwrite the work of the next one.
	Claim time.Time
	// CheckedAt is the time of the check.
	CheckedAt time.Time
	// NextCheckAt is when the domain is due again.
	NextCheckAt time.Time
	// Failures is the new consecutive failure count.
	Failures int
}

// DomainStatusChange is one status transition of a domain.
type DomainStatusChange struct {
	// Domain is the domain after the change.
	Domain Domain
	// From is the status before the change (Domain.Status is the new one).
	From DomainStatus
	// At is when the change happened.
	At time.Time
}

// DNSRecordPurpose says why a DNS record is required.
type DNSRecordPurpose string

// Record purposes.
const (
	DNSOwnership  DNSRecordPurpose = "ownership"
	DNSSPF        DNSRecordPurpose = "spf"
	DNSDKIM       DNSRecordPurpose = "dkim"
	DNSDMARC      DNSRecordPurpose = "dmarc"
	DNSReturnPath DNSRecordPurpose = "return_path"
	DNSMX         DNSRecordPurpose = "mx"
	DNSMTASTS     DNSRecordPurpose = "mta_sts"
	DNSTLSRPT     DNSRecordPurpose = "tls_rpt"
	// DNSClientConfig is the autoconfig and autodiscover CNAMEs and the SRV
	// discovery records of an inbox domain (docs/DNS.md "Mail-client autoconfig").
	DNSClientConfig DNSRecordPurpose = "client_config"
	// DNSTracking is the links.<domain> CNAME to the platform's tracking
	// host, which serves click and open tracking (docs/DNS.md "Click and
	// open tracking").
	DNSTracking DNSRecordPurpose = "tracking"
	// DNSBIMI is the default._bimi.<domain> TXT record that points mail
	// clients at the domain's brand logo; it is in the plan only while DMARC
	// is enforced (docs/DNS.md "BIMI").
	DNSBIMI DNSRecordPurpose = "bimi"
)

// DNSRecordType is a DNS resource record type.
type DNSRecordType string

// Record types.
const (
	DNSTypeTXT   DNSRecordType = "TXT"
	DNSTypeCNAME DNSRecordType = "CNAME"
	DNSTypeMX    DNSRecordType = "MX"
	// DNSTypeSRV values are "<weight> <port> <target>" (FormatSRVValue); the
	// priority is DNSRecord.Priority.
	DNSTypeSRV DNSRecordType = "SRV"
)

// DNSRecord is one record a customer must publish.
type DNSRecord struct {
	// Purpose says why the record is needed.
	Purpose DNSRecordPurpose
	// Type is the record type.
	Type DNSRecordType
	// Name is the FQDN owner name.
	Name string
	// Value is the expected value; for SRV "<weight> <port> <target>"
	// (FormatSRVValue).
	Value string
	// Priority is the MX or SRV priority (0 for other types).
	Priority uint16
	// TTL is the suggested TTL in seconds.
	TTL uint32
	// Required reports whether activation needs the record.
	Required bool
	// DKIMKey is set on the CNAME of a delegated DKIM selector: the TXT
	// value (v=DKIM1; k=...; p=...) the CNAME's target must serve. It is
	// what verification compares; it is not published and not stored with
	// the check.
	DKIMKey string
}

// DNSCheckStatus is the outcome of checking one record.
type DNSCheckStatus string

// Check outcomes.
const (
	DNSCheckPending  DNSCheckStatus = "pending"
	DNSCheckVerified DNSCheckStatus = "verified"
	DNSCheckMissing  DNSCheckStatus = "missing"
	DNSCheckMismatch DNSCheckStatus = "mismatch"
	DNSCheckError    DNSCheckStatus = "error"
)

// DNSCheck is the verification state of one record of a domain's plan.
type DNSCheck struct {
	// Record is the expected record.
	Record DNSRecord
	// Status is the outcome.
	Status DNSCheckStatus
	// Observed are the values found in DNS.
	Observed []string
	// Fix is the human-readable fix instruction (empty when verified).
	Fix string
	// CheckedAt is the time of the check.
	CheckedAt time.Time
}

// MX is one MX record returned by a resolver.
type MX struct {
	// Host is the mail exchanger FQDN without trailing dot.
	Host string
	// Preference is the MX preference (lower is preferred).
	Preference uint16
}

// DomainInboxCounts is what hangs off a domain in the hosted-mailbox
// feature. A domain that still has any of it cannot be deleted: the
// mailboxes hold mail, and the aliases and routes decide where mail goes.
type DomainInboxCounts struct {
	// Mailboxes is the number of mailboxes.
	Mailboxes int
	// Aliases is the number of aliases.
	Aliases int
	// Routes is the number of inbound routes.
	Routes int
}

// InUse reports whether the domain has any mailbox, alias or inbound route.
func (c DomainInboxCounts) InUse() bool { return c.Mailboxes+c.Aliases+c.Routes > 0 }

// CanPause reports whether a customer may pause sending from a domain in
// this status: the states that are not already stopped and are not the
// platform's (suspended).
func (s DomainStatus) CanPause() bool {
	return s == DomainPending || s == DomainActive || s == DomainDegradedDNS
}
