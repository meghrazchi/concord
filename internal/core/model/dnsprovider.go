package model

import (
	"strings"
	"time"
)

// DNSConnectionStatus is the health of a DNS provider connection.
type DNSConnectionStatus string

// Connection states (PLAN.md §3 dns_provider_connections).
const (
	// DNSConnectionActive: the last provider call succeeded.
	DNSConnectionActive DNSConnectionStatus = "active"
	// DNSConnectionFailing: the last provider call failed; LastErrorCode says
	// why. A failing connection is still used by the next apply.
	DNSConnectionFailing DNSConnectionStatus = "failing"
)

// Valid reports whether s is a known status.
func (s DNSConnectionStatus) Valid() bool {
	return s == DNSConnectionActive || s == DNSConnectionFailing
}

// DNSProviderErrorCode is a stable, secret-free classification of a DNS
// provider failure. Provider error messages are never stored, logged or
// returned: they are third-party text that may echo request data.
type DNSProviderErrorCode string

// Provider error codes.
const (
	// DNSErrAuth: the provider rejected the credentials (401/403).
	DNSErrAuth DNSProviderErrorCode = "auth_failed"
	// DNSErrZoneNotFound: the zone does not exist or the token cannot see it.
	DNSErrZoneNotFound DNSProviderErrorCode = "zone_not_found"
	// DNSErrRateLimited: the provider throttled the request (429).
	DNSErrRateLimited DNSProviderErrorCode = "rate_limited"
	// DNSErrTimeout: the provider did not answer in time.
	DNSErrTimeout DNSProviderErrorCode = "timeout"
	// DNSErrUnavailable: the provider failed (5xx or a network error).
	DNSErrUnavailable DNSProviderErrorCode = "provider_unavailable"
	// DNSErrRejected: the provider refused a change (4xx other than the
	// above, for example a record the zone cannot hold).
	DNSErrRejected DNSProviderErrorCode = "change_rejected"
	// DNSErrIncomplete: the provider did not make the whole change (a call
	// stopped partway, or reported success but the zone read back does not
	// show the change). The affected records were put back as they were.
	DNSErrIncomplete DNSProviderErrorCode = "change_incomplete"
	// DNSErrPartial: a change stopped partway and could not be undone; the
	// zone holds part of it. A person must check the named records.
	DNSErrPartial DNSProviderErrorCode = "partially_applied"
)

// Valid reports whether c is a known code.
func (c DNSProviderErrorCode) Valid() bool {
	switch c {
	case DNSErrAuth, DNSErrZoneNotFound, DNSErrRateLimited, DNSErrTimeout, DNSErrUnavailable, DNSErrRejected,
		DNSErrIncomplete, DNSErrPartial:
		return true
	default:
		return false
	}
}

// Temporary reports whether the same call may succeed later unchanged.
func (c DNSProviderErrorCode) Temporary() bool {
	return c == DNSErrRateLimited || c == DNSErrTimeout || c == DNSErrUnavailable || c == DNSErrIncomplete
}

// DNSProviderError is a classified provider failure. It carries no
// provider text, so it is safe to log and to return to callers.
type DNSProviderError struct {
	// Code classifies the failure.
	Code DNSProviderErrorCode
	// Name and Type identify the record set a DNSErrPartial failure left
	// half changed (empty otherwise). They are the tenant's own record
	// name, never provider text.
	Name string
	Type DNSRecordType
}

func (e *DNSProviderError) Error() string { return "dns provider: " + string(e.Code) }

// DNSConnection is a customer's delegated access to the DNS zone of one of
// its domains (ADR-016, PLAN.md §3 dns_provider_connections). The
// credentials are write-only: they are sealed by the ports.KeyManager with
// DNSCredentialsAAD and never leave the Mail Core in clear.
type DNSConnection struct {
	// ID is the connection ID.
	ID DNSConnectionID
	// OrgID is the owning organization.
	OrgID OrgID
	// DomainID is the domain whose records the connection publishes (one
	// connection per domain).
	DomainID DomainID
	// Provider is the provider name ("cloudflare", "hetzner", ...).
	Provider string
	// Zone is the provider zone that holds the domain (the domain itself or
	// a parent), lower-case A-label without trailing dot.
	Zone string
	// CredentialsSealed are the provider credentials (a JSON object of
	// provider fields), envelope-encrypted.
	CredentialsSealed []byte
	// Status is the health of the last provider call.
	Status DNSConnectionStatus
	// LastErrorCode classifies the last failure (empty while active).
	LastErrorCode DNSProviderErrorCode
	// LastAppliedAt is the time of the last applied (not dry-run) plan.
	LastAppliedAt time.Time
	// CreatedAt is the creation time.
	CreatedAt time.Time
	// UpdatedAt is the time of the last status change.
	UpdatedAt time.Time
}

// DNSConnectionState is a status update of a connection.
type DNSConnectionState struct {
	// Status is the new status.
	Status DNSConnectionStatus
	// LastErrorCode is set when Status is failing, empty otherwise.
	LastErrorCode DNSProviderErrorCode
	// AppliedAt, when set, becomes LastAppliedAt.
	AppliedAt time.Time
	// At is the time of the update.
	At time.Time
}

// MaxDNSApplyLeaseHolderLen bounds the holder of an apply lease.
const MaxDNSApplyLeaseHolderLen = 64

// CheckDNSApplyLease validates the arguments of an apply lease.
func CheckDNSApplyLease(holder string, ttl time.Duration) error {
	if holder == "" || len(holder) > MaxDNSApplyLeaseHolderLen {
		return Invalid("holder", "must be 1-64 bytes")
	}
	if ttl <= 0 {
		return Invalid("ttl", "must be positive")
	}
	return nil
}

// CheckDNSConnectionState validates a status update.
func CheckDNSConnectionState(s DNSConnectionState) error {
	switch {
	case !s.Status.Valid():
		return Invalid("status", "unknown connection status")
	case s.Status == DNSConnectionActive && s.LastErrorCode != "":
		return Invalid("last_error_code", "must be empty for an active connection")
	case s.Status == DNSConnectionFailing && !s.LastErrorCode.Valid():
		return Invalid("last_error_code", "a failing connection needs a known error code")
	case s.At.IsZero():
		return Invalid("at", "must be set")
	}
	return nil
}

// MaxDNSProviderNameLen bounds a provider name.
const MaxDNSProviderNameLen = 32

// ValidDNSProviderName reports whether name has the provider-name syntax
// ([a-z0-9_], 1-32 characters). Whether the provider is supported is
// decided by the provider registry.
func ValidDNSProviderName(name string) bool {
	if name == "" || len(name) > MaxDNSProviderNameLen {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// CheckDNSConnection applies the ports.DNSConnectionStore create rules to c
// for orgID.
func CheckDNSConnection(orgID OrgID, connection *DNSConnection) error {
	switch {
	case connection.ID == "" || connection.DomainID == "" || orgID == "" || connection.OrgID != orgID:
		return Invalid("dns_connection", "id and domain_id are required and org_id must match the tenant")
	case !ValidDNSProviderName(connection.Provider):
		return Invalid("provider", "must be 1-32 characters [a-z0-9_]")
	case connection.Zone == "" || len(connection.Zone) > 253 || connection.Zone != strings.ToLower(connection.Zone) || strings.HasSuffix(connection.Zone, "."):
		return Invalid("zone", "must be a lower-case domain name without a trailing dot")
	case len(connection.CredentialsSealed) == 0:
		return Invalid("credentials", "the sealed credentials are required")
	case connection.CreatedAt.IsZero():
		return Invalid("created_at", "must be set")
	}
	return CheckDNSConnectionState(DNSConnectionState{Status: connection.Status, LastErrorCode: connection.LastErrorCode, At: connection.CreatedAt})
}

// DNSCredentialsAAD is the associated data that binds sealed provider
// credentials to their connection, so a ciphertext copied to another
// connection, provider or tenant cannot be opened.
func DNSCredentialsAAD(orgID OrgID, id DNSConnectionID, provider string) []byte {
	return []byte(strings.Join([]string{"dns.credentials", string(orgID), string(id), provider}, "|"))
}

// ZoneRecord is one resource record as a DNS provider reports it.
type ZoneRecord struct {
	// Name is the FQDN owner name, lower case, without trailing dot.
	Name string
	// Type is the record type (any type the provider holds, not only the
	// ones Concord writes).
	Type DNSRecordType
	// Value is the TXT text, the CNAME or MX target (without trailing dot),
	// "<weight> <port> <target>" for SRV (FormatSRVValue), or the
	// provider's presentation of other types.
	Value string
	// Priority is the MX or SRV preference (0 for other types).
	Priority uint16
	// TTL is the record TTL in seconds.
	TTL uint32
}

// Same reports whether r and o are the same record: name and type, the
// value (CNAME, MX and SRV targets and names compared without case and
// trailing dot) and, for MX and SRV, the priority. TTLs are ignored.
func (r ZoneRecord) Same(other ZoneRecord) bool {
	host := func(v string) string { return strings.ToLower(strings.TrimSuffix(v, ".")) }
	if host(r.Name) != host(other.Name) || r.Type != other.Type {
		return false
	}
	switch r.Type {
	case DNSTypeCNAME:
		return host(r.Value) == host(other.Value)
	case DNSTypeMX:
		return host(r.Value) == host(other.Value) && r.Priority == other.Priority
	case DNSTypeSRV:
		return SameSRV(r.Value, other.Value) && r.Priority == other.Priority
	default:
		return r.Value == other.Value
	}
}

// DNSApplyAction is what applying the plan does (or would do) to one record.
type DNSApplyAction string

// Apply actions.
const (
	// DNSApplyCreate: the record is missing and is added.
	DNSApplyCreate DNSApplyAction = "create"
	// DNSApplyUpdate: a Concord-owned record (or the SPF record, merged) is
	// changed.
	DNSApplyUpdate DNSApplyAction = "update"
	// DNSApplyUnchanged: the record is already right.
	DNSApplyUnchanged DNSApplyAction = "unchanged"
	// DNSApplyConflict: the zone holds something Concord will not overwrite;
	// Detail says what to fix by hand.
	DNSApplyConflict DNSApplyAction = "conflict"
	// DNSApplySkip: the record is optional and not published automatically
	// (MX, MTA-STS, TLS-RPT).
	DNSApplySkip DNSApplyAction = "skip"
)

// DNSApplyChange is the outcome for one record of the DNS plan.
type DNSApplyChange struct {
	// Record is the record as it is (or would be) published; for SPF it is
	// the merged record.
	Record DNSRecord
	// Action is what happens to it.
	Action DNSApplyAction
	// Previous are the values found at the record's name and type before.
	Previous []string
	// Reason is a stable code for conflicts and skips (empty otherwise).
	Reason string
	// Detail explains a conflict or skip in plain language.
	Detail string
}

// DNSApplyResult is the result of applying (or dry-running) a domain's DNS
// plan through its provider connection.
type DNSApplyResult struct {
	// Domain is the domain after the apply (and the verification that
	// follows a real apply).
	Domain Domain
	// Connection is the connection after the apply.
	Connection DNSConnection
	// DryRun reports that nothing was written.
	DryRun bool
	// Changes has one entry per record of the plan, in plan order.
	Changes []DNSApplyChange
	// Checks are the verification results after a real apply that wrote
	// something or found every record in place (empty for a dry run).
	Checks []DNSCheck
}
