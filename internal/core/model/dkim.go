package model

import (
	"strings"
	"time"
)

// DKIMAlgorithm is a DKIM signing algorithm (RFC 6376, RFC 8463).
type DKIMAlgorithm string

// DKIM algorithms. Every active domain signs with both (dual signing).
const (
	DKIMRSASHA256     DKIMAlgorithm = "rsa-sha256"
	DKIMEd25519SHA256 DKIMAlgorithm = "ed25519-sha256"
)

// Valid reports whether a is a known algorithm.
func (a DKIMAlgorithm) Valid() bool { return a == DKIMRSASHA256 || a == DKIMEd25519SHA256 }

// DKIMKeyStatus is the rotation state of a DKIM key.
type DKIMKeyStatus string

// DKIM key states: pending (published, not signing yet), active (signing),
// retired (kept published until in-flight messages are verified).
const (
	DKIMKeyPending DKIMKeyStatus = "pending"
	DKIMKeyActive  DKIMKeyStatus = "active"
	DKIMKeyRetired DKIMKeyStatus = "retired"
)

// Valid reports whether s is a known state.
func (s DKIMKeyStatus) Valid() bool {
	return s == DKIMKeyPending || s == DKIMKeyActive || s == DKIMKeyRetired
}

// DKIMKey is one DKIM key pair of a domain. The private key is stored only
// sealed by the ports.KeyManager with DKIMKeyAAD as associated data.
type DKIMKey struct {
	// OrgID is the owning organization.
	OrgID OrgID
	// DomainID is the signing domain.
	DomainID DomainID
	// Selector is the DNS selector (<selector>._domainkey.<domain>).
	Selector string
	// Algorithm is the signing algorithm.
	Algorithm DKIMAlgorithm
	// PublicKey is the key as published in the p= tag, before base64:
	// PKIX DER for RSA, the raw 32 bytes for Ed25519.
	PublicKey []byte
	// PrivateKeySealed is the KeyManager ciphertext of the PKCS #8 DER
	// private key.
	PrivateKeySealed []byte
	// Status is the rotation state.
	Status DKIMKeyStatus
	// CreatedAt is when the key was generated.
	CreatedAt time.Time
}

// DKIMKeyAAD is the associated data that binds a sealed DKIM private key to
// its owner, so a ciphertext copied to another domain or tenant cannot be
// opened.
func DKIMKeyAAD(orgID OrgID, domainID DomainID, selector string, alg DKIMAlgorithm) []byte {
	return []byte(strings.Join([]string{"dkim", string(orgID), string(domainID), selector, string(alg)}, "|"))
}
