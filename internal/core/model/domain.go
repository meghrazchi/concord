package model

import (
	"strings"
	"time"
)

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
	// OwnershipInherited is whether the domain is a subdomain that took its
	// ownership from a verified parent domain of the same organization
	// (setting domains.inherit_parent_ownership). Its ownership check
	// passes while the parent stays verified.
	OwnershipInherited bool
	// OwnershipMissingSince is when the drift loop first found the
	// ownership record of an active or degraded domain missing (zero while
	// the record verifies). After the grace period the domain is paused.
	OwnershipMissingSince time.Time
	// PausedReason says why the platform paused the domain (PausedOwnershipLost);
	// empty for a pause the customer asked for and for domains not paused.
	PausedReason string
}

// PausedOwnershipLost is Domain.PausedReason of a domain the drift loop
// paused because its ownership record stayed missing past the grace period.
const PausedOwnershipLost = "ownership_lost"

// DomainClaim is an organization's claim on a name that another organization
// added but has not verified. The claimer publishes Token at _concord.<Name>
// (TXT, or the CNAME form); when it verifies, the claimer takes the name
// over. It never holds anything of the other organization.
type DomainClaim struct {
	// ID identifies the claim. It is a domain ID: the domain the claimer
	// ends up with has the same ID, so the identifier it holds stays valid.
	ID DomainID
	// OrgID is the claiming organization.
	OrgID OrgID
	// Name is the claimed domain name.
	Name string
	// Token is the ownership token the claimer publishes.
	Token string
	// CreatedAt is when the claim started.
	CreatedAt time.Time
	// ExpiresAt is when the claim lapses if it has not verified.
	ExpiresAt time.Time
}

// DomainEndReason says why a domain left its organization without a delete
// request of that organization.
type DomainEndReason string

// Reasons a domain ended.
const (
	// DomainReleased: unverified past the polling window.
	DomainReleased DomainEndReason = "released"
	// DomainTakenOver: another organization verified its own claim.
	DomainTakenOver DomainEndReason = "taken_over"
	// DomainTransferred: staff resolved a dispute for another organization.
	DomainTransferred DomainEndReason = "transferred"
)

// DomainEnd is a domain that left its organization (reported to
// ports.DomainEvents inside the transaction that removed it).
type DomainEnd struct {
	// OrgID is the organization that lost the domain.
	OrgID OrgID
	// DomainID and Name identify the lost domain.
	DomainID DomainID
	Name     string
	// Reason says why.
	Reason DomainEndReason
	// At is when it happened.
	At time.Time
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

// DisputeID identifies a domain dispute ("dsp_...").
type DisputeID string

// NewDisputeID formats u as a DisputeID.
func NewDisputeID(u UUID) DisputeID { return DisputeID(formatID(PrefixDispute, u)) }

// ParseDisputeID validates s and returns it as a DisputeID.
func ParseDisputeID(s string) (DisputeID, error) {
	return parseTyped[DisputeID](PrefixDispute, "dispute_id", s)
}

// UUID returns the underlying UUID.
func (id DisputeID) UUID() (UUID, error) { return parseID(PrefixDispute, "dispute_id", string(id)) }

// DisputeStatus is the state of a domain dispute.
type DisputeStatus string

// Dispute states.
const (
	DisputeOpen        DisputeStatus = "open"
	DisputeTransferred DisputeStatus = "transferred"
	DisputeRejected    DisputeStatus = "rejected"
)

// Valid reports whether s is a known status.
func (s DisputeStatus) Valid() bool {
	return s == DisputeOpen || s == DisputeTransferred || s == DisputeRejected
}

// DisputeDecision is the staff decision that resolves a dispute.
type DisputeDecision string

// Decisions.
const (
	DecisionTransfer DisputeDecision = "transfer"
	DecisionReject   DisputeDecision = "reject"
)

// Valid reports whether d is a known decision.
func (d DisputeDecision) Valid() bool { return d == DecisionTransfer || d == DecisionReject }

// Status returns the dispute status a decision leads to.
func (d DisputeDecision) Status() DisputeStatus {
	if d == DecisionTransfer {
		return DisputeTransferred
	}
	return DisputeRejected
}

// Limits of the free text of a dispute.
const (
	MaxDisputeContactLen = 1000
	MaxDisputeReasonLen  = 2000
	MaxDisputeTicketLen  = 64
)

// DomainDispute is an organization's dispute of a verified domain that it
// says belongs to it. The organization publishes Token at _concord.<Name> as
// evidence; staff decide (docs/OPERATIONS.md, "Resolving a domain dispute").
// It lives in the opener's tenant; the organization that owns the name never
// sees the dispute, only the audit rows of its outcome.
type DomainDispute struct {
	// ID identifies the dispute.
	ID DisputeID
	// OrgID is the organization that opened it.
	OrgID OrgID
	// Name is the disputed domain name.
	Name string
	// Contact is how staff reach the opener (free text, no more than
	// MaxDisputeContactLen bytes).
	Contact string
	// Token is the fresh ownership token the opener publishes as evidence.
	Token string
	// Status is open until staff decide.
	Status DisputeStatus
	// CreatedAt is when it was opened.
	CreatedAt time.Time
	// ResolvedAt, ResolvedBy, Reason and Ticket describe the decision (zero
	// while open).
	ResolvedAt time.Time
	ResolvedBy string
	Reason     string
	Ticket     string
}

// DomainRef names a domain of an organization.
type DomainRef struct {
	OrgID    OrgID
	DomainID DomainID
}

// DisputeResolution is the staff decision that resolves a dispute.
type DisputeResolution struct {
	// Decision is transfer or reject.
	Decision DisputeDecision
	// Reason and Ticket justify it; both are required.
	Reason string
	Ticket string
	// ResolvedBy is the staff member (their ID), ResolvedAt the time.
	ResolvedBy string
	ResolvedAt time.Time
}

// Validate checks that the resolution is complete.
func (r DisputeResolution) Validate() error {
	switch {
	case !r.Decision.Valid():
		return Invalid("decision", "must be transfer or reject")
	case strings.TrimSpace(r.Reason) == "" || len(r.Reason) > MaxDisputeReasonLen:
		return Invalid("reason", "is required and at most 2000 bytes")
	case strings.TrimSpace(r.Ticket) == "" || len(r.Ticket) > MaxDisputeTicketLen:
		return Invalid("ticket", "is required and at most 64 bytes")
	case r.ResolvedBy == "" || len(r.ResolvedBy) > 64:
		return Invalid("resolved_by", "is required and at most 64 bytes")
	case r.ResolvedAt.IsZero():
		return Invalid("resolved_at", "must be set")
	}
	return nil
}

// MaxDisputePage bounds one ListDomainDisputes.
const MaxDisputePage = 100

// DomainDisputeQuery selects disputes for the staff console.
type DomainDisputeQuery struct {
	// Status filters by status; empty means every status.
	Status DisputeStatus
	// After is the dispute after which the page starts (empty: the first).
	After DisputeID
	// AfterCreatedAt is After's CreatedAt (the sort key), required with After.
	AfterCreatedAt time.Time
	// Limit is the page size, 1 to MaxDisputePage.
	Limit int
}

// Validate checks the query.
func (q DomainDisputeQuery) Validate() error {
	switch {
	case q.Status != "" && !q.Status.Valid():
		return Invalid("status", "must be open, transferred or rejected")
	case q.Limit < 1 || q.Limit > MaxDisputePage:
		return Invalid("limit", "must be between 1 and 100")
	case (q.After == "") != q.AfterCreatedAt.IsZero():
		return Invalid("after", "needs both the dispute and its creation time")
	}
	return nil
}

// Validate checks a dispute before it is stored.
func (d DomainDispute) Validate() error {
	switch {
	case d.ID == "" || d.Name == "" || d.Token == "":
		return Invalid("dispute", "id, name and token are required")
	case strings.TrimSpace(d.Contact) == "" || len(d.Contact) > MaxDisputeContactLen:
		return Invalid("contact", "is required and at most 1000 bytes")
	case d.CreatedAt.IsZero():
		return Invalid("created_at", "must be set")
	}
	return nil
}

// Validate checks a claim before it is stored.
func (c DomainClaim) Validate() error {
	switch {
	case c.ID == "" || c.Name == "" || c.Token == "":
		return Invalid("claim", "id, name and token are required")
	case c.CreatedAt.IsZero() || !c.ExpiresAt.After(c.CreatedAt):
		return Invalid("expires_at", "must be after created_at")
	}
	return nil
}
