package model

import "time"

// CredentialKind is the kind of a credential (docs/API.md §1).
type CredentialKind string

// Credential kinds; the value is the key prefix segment.
const (
	CredentialLive CredentialKind = "live"
	CredentialTest CredentialKind = "test"
	CredentialSMTP CredentialKind = "smtp"
	CredentialMCP  CredentialKind = "mcp"
	// CredentialMailbox is not a stored key kind (Valid is false): it is the
	// kind of the principal of a mail client logged in to SMTP submission
	// with a mailbox app password. The core accepts it only for SMTP
	// submission (rpc: mailboxProcedures).
	CredentialMailbox CredentialKind = "mailbox"
	// CredentialScheduler is not a stored key kind (Valid is false) either:
	// it is the kind of the principal the core builds to run a schedule. It
	// is never authenticated and no RPC accepts it.
	CredentialScheduler CredentialKind = "scheduler"
	// CredentialSession is not a stored key kind (Valid is false) either: it
	// is the kind of the principal of a console session that calls the REST
	// API (the member's role scopes, the member as the actor). Only the
	// console adapter can present one (rpc: sessionAuthenticator).
	CredentialSession CredentialKind = "session"
)

// Valid reports whether k is a known kind.
func (k CredentialKind) Valid() bool {
	switch k {
	case CredentialLive, CredentialTest, CredentialSMTP, CredentialMCP:
		return true
	default:
		return false
	}
}

// Credential is a stored API, SMTP or MCP key. The secret itself is never
// stored; SecretHash holds its Argon2id hash in PHC string form.
type Credential struct {
	// ID is the credential ID.
	ID CredentialID
	// OrgID is the owning organization.
	OrgID OrgID
	// Name is a human-readable label.
	Name string
	// Kind is the key kind.
	Kind CredentialKind
	// KeyID is the 12-character public key id; globally unique.
	KeyID string
	// SecretHash is the encoded hash of the secret.
	SecretHash string
	// Scopes are the granted permissions.
	Scopes []Scope
	// DomainID is the optional domain binding.
	DomainID DomainID
	// AllowedFrom is the optional sender restriction.
	AllowedFrom string
	// CreatedAt is the creation time.
	CreatedAt time.Time
	// LastUsedAt is the last successful authentication (zero if never).
	LastUsedAt time.Time
	// RevokedAt is the revocation time (zero while active).
	RevokedAt time.Time
}

// Revoked reports whether the credential has been revoked.
func (c Credential) Revoked() bool { return !c.RevokedAt.IsZero() }

// Principal returns the principal the credential authenticates as.
func (c Credential) Principal() Principal {
	return Principal{
		OrgID:        c.OrgID,
		CredentialID: c.ID,
		Kind:         c.Kind,
		Scopes:       append([]Scope(nil), c.Scopes...),
		DomainID:     c.DomainID,
		AllowedFrom:  c.AllowedFrom,
	}
}
