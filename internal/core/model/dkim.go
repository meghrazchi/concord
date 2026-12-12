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

// DKIMMode says where a domain's DKIM key records are published.
type DKIMMode string

// DKIM modes. In direct mode the customer publishes each key as a TXT
// record at <selector>._domainkey.<domain>; a rotation adds new records to
// their zone. In delegated mode the customer publishes one CNAME per
// selector once, pointing into Concord's _dk zone, and Concord publishes
// and rotates the TXT records there (docs/DNS.md, "CNAME-delegated DKIM").
const (
	DKIMModeDirect    DKIMMode = "direct"
	DKIMModeDelegated DKIMMode = "delegated"
)

// Valid reports whether m is a known mode (the empty mode is not).
func (m DKIMMode) Valid() bool { return m == DKIMModeDirect || m == DKIMModeDelegated }

// Effective returns the mode of a domain: the empty value, which domains
// created before delegation existed read as, is direct.
func (m DKIMMode) Effective() DKIMMode {
	if m == "" {
		return DKIMModeDirect
	}
	return m
}

// DKIMKeyStatus is the rotation state of a DKIM key.
type DKIMKeyStatus string

// DKIM key states: pending (published, not signing yet), active (signing),
// retired (kept published until in-flight messages are verified, then
// erased: ErasedAt set and the sealed private key cleared).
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
	// private key; empty only once the key is erased (ErasedAt).
	PrivateKeySealed []byte
	// Status is the rotation state.
	Status DKIMKeyStatus
	// CreatedAt is when the key was generated.
	CreatedAt time.Time
	// ActivatedAt is when the key started signing; zero for a key that
	// signs since it was created (ActiveSince falls back to CreatedAt).
	ActivatedAt time.Time
	// PendingVerifiedAt is, for a pending key, the first check that found
	// its key set published; zero before (and again after a check that
	// found it missing).
	PendingVerifiedAt time.Time
	// RetiredAt is when the key stopped signing (zero unless retired).
	RetiredAt time.Time
	// ErasedAt is when the retired key left the DNS plan and its sealed
	// private key was erased (zero before).
	ErasedAt time.Time
}

// ActiveSince is when the key started signing: ActivatedAt, or CreatedAt
// for keys that sign since they were created.
func (k *DKIMKey) ActiveSince() time.Time {
	if !k.ActivatedAt.IsZero() {
		return k.ActivatedAt
	}
	return k.CreatedAt
}

// Erased reports whether the key's private key was erased.
func (k *DKIMKey) Erased() bool { return !k.ErasedAt.IsZero() }

// CheckDKIMKey validates k for storage in orgID: the tenant, selector,
// public key, algorithm, status and creation time are required; the sealed
// private key is required unless the key is erased, and only a retired key
// can be erased (without a private key).
func CheckDKIMKey(orgID OrgID, k *DKIMKey) error {
	if orgID == "" || k.OrgID != orgID || k.Selector == "" || len(k.PublicKey) == 0 {
		return Invalid("dkim_key", "selector and public key are required and org_id must match the tenant")
	}
	if !k.Algorithm.Valid() || !k.Status.Valid() {
		return Invalid("dkim_key", "unknown algorithm or status")
	}
	if k.CreatedAt.IsZero() {
		return Invalid("created_at", "is required")
	}
	switch {
	case k.Erased() && (k.Status != DKIMKeyRetired || len(k.PrivateKeySealed) > 0):
		return Invalid("dkim_key", "only a retired key can be erased, and an erased key has no private key")
	case !k.Erased() && len(k.PrivateKeySealed) == 0:
		return Invalid("dkim_key", "the sealed private key is required")
	}
	return nil
}

// DKIMRotationRef names a domain the DKIM rotator has work for
// (ports.DomainStore.ListDKIMRotationDue).
type DKIMRotationRef struct {
	// OrgID is the owning organization.
	OrgID OrgID
	// DomainID is the domain.
	DomainID DomainID
}

// DKIMRotationQuery selects the domains with DKIM rotation work: a pending
// key set to advance, retired keys to erase, or an active domain whose
// signing keys are old enough to rotate.
type DKIMRotationQuery struct {
	// ActiveBefore selects active domains with no pending key whose newest
	// active key signs since (DKIMKey.ActiveSince) at or before it.
	ActiveBefore time.Time
	// RetiredBefore selects domains with a retired key not erased yet that
	// was retired at or before it.
	RetiredBefore time.Time
	// After is the keyset cursor: only domains whose ID sorts after it
	// (empty for the first page).
	After DomainID
	// Limit bounds the result (1 to MaxDKIMRotationBatch).
	Limit int
}

// MaxDKIMRotationBatch bounds DKIMRotationQuery.Limit.
const MaxDKIMRotationBatch = 1000

// Validate checks the query: both times are required and Limit is between
// 1 and MaxDKIMRotationBatch.
func (q DKIMRotationQuery) Validate() error {
	if q.ActiveBefore.IsZero() || q.RetiredBefore.IsZero() {
		return Invalid("dkim_rotation_query", "active_before and retired_before are required")
	}
	if q.Limit < 1 || q.Limit > MaxDKIMRotationBatch {
		return Invalid("limit", "must be between 1 and 1000")
	}
	return nil
}

// DKIMKeyAAD is the associated data that binds a sealed DKIM private key to
// its owner, so a ciphertext copied to another domain or tenant cannot be
// opened.
func DKIMKeyAAD(orgID OrgID, domainID DomainID, selector string, alg DKIMAlgorithm) []byte {
	return []byte(strings.Join([]string{"dkim", string(orgID), string(domainID), selector, string(alg)}, "|"))
}
