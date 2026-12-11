package model

import (
	"bytes"
	"slices"
	"time"
)

// Passkeys (WebAuthn): the public-key credentials a console user registered
// and the single-use challenges of the registration and sign-in ceremonies.
// Only the public key is stored; the private key never leaves the user's
// authenticator.

// MaxPasskeysPerUser bounds the passkeys of one user.
const MaxPasskeysPerUser = 10

// MaxPasskeyNameLen bounds a passkey's display name, in bytes.
const MaxPasskeyNameLen = 100

// Passkey is one registered WebAuthn credential of a user.
type Passkey struct {
	// ID is the passkey ID, safe to show and log.
	ID PasskeyID
	// UserID owns the passkey.
	UserID UserID
	// CredentialID is the authenticator's credential ID (the lookup key of
	// a sign-in).
	CredentialID []byte
	// PublicKey is the COSE-encoded public key.
	PublicKey []byte
	// Name is the label the user gave it ("Work laptop").
	Name string
	// AttestationType is the attestation type the registration reported
	// ("none" when the authenticator sent no attestation).
	AttestationType string
	// AAGUID identifies the authenticator model (16 bytes, or empty).
	AAGUID []byte
	// Transports are the transports the authenticator reported.
	Transports []string
	// SignCount is the highest signature counter seen. An authenticator that
	// has no counter always reports 0.
	SignCount uint32
	// BackupEligible is whether the credential may be synced (a passkey of
	// a password manager or a platform account).
	BackupEligible bool
	// BackupState is whether the credential is currently synced.
	BackupState bool
	// CreatedAt is the registration time.
	CreatedAt time.Time
	// LastUsedAt is the last successful sign-in; zero if never used.
	LastUsedAt time.Time
	// CloneSuspectedAt is when a signature counter went backwards, which
	// means the credential may have been copied; zero while no such sign-in
	// happened. A flagged passkey no longer signs anyone in.
	CloneSuspectedAt time.Time
}

// Usable reports whether the passkey may authenticate.
func (p Passkey) Usable() bool { return p.CloneSuspectedAt.IsZero() }

// HasCredentialID reports whether id is the passkey's credential ID.
func (p Passkey) HasCredentialID(id []byte) bool { return bytes.Equal(p.CredentialID, id) }

// Clone returns a deep copy.
func (p Passkey) Clone() Passkey {
	p.CredentialID = bytes.Clone(p.CredentialID)
	p.PublicKey = bytes.Clone(p.PublicKey)
	p.AAGUID = bytes.Clone(p.AAGUID)
	p.Transports = slices.Clone(p.Transports)
	return p
}

// PasskeyPurpose is what a ceremony challenge is for.
type PasskeyPurpose string

// Challenge purposes.
const (
	// PasskeyRegister adds a passkey to the signed-in user.
	PasskeyRegister PasskeyPurpose = "register"
	// PasskeyLogin signs a user in with a passkey alone (usernameless).
	PasskeyLogin PasskeyPurpose = "login"
	// PasskeyMFA completes a password login whose user has a passkey.
	PasskeyMFA PasskeyPurpose = "mfa"
)

// Valid reports whether p is a known purpose.
func (p PasskeyPurpose) Valid() bool {
	switch p {
	case PasskeyRegister, PasskeyLogin, PasskeyMFA:
		return true
	default:
		return false
	}
}

// PasskeyChallenge is the state of one ceremony between its two steps. Only
// the SHA-256 of the token the client holds is stored; the challenge itself
// is inside SessionData (the WebAuthn library's serialized session).
type PasskeyChallenge struct {
	// TokenHash is the SHA-256 of the challenge token (TokenHashLen bytes).
	TokenHash []byte
	// UserID is the user the ceremony is for; empty for a usernameless
	// sign-in.
	UserID UserID
	// Purpose is what the ceremony is for.
	Purpose PasskeyPurpose
	// SessionData is the serialized ceremony state.
	SessionData []byte
	// CreatedAt is the creation time.
	CreatedAt time.Time
	// ExpiresAt ends the challenge.
	ExpiresAt time.Time
}

// Validate reports ErrInvalid for a passkey the store must not accept.
func (p Passkey) Validate() error {
	switch {
	case p.ID == "" || p.UserID == "":
		return Invalid("passkey", "id and user are required")
	case len(p.CredentialID) == 0 || len(p.PublicKey) == 0:
		return Invalid("passkey", "credential id and public key are required")
	case p.Name == "" || len(p.Name) > MaxPasskeyNameLen:
		return Invalid("name", "must be 1 to 100 bytes")
	case len(p.AAGUID) != 0 && len(p.AAGUID) != 16:
		return Invalid("aaguid", "must be empty or 16 bytes")
	case p.CreatedAt.IsZero():
		return Invalid("created_at", "is required")
	}
	return nil
}

// Validate reports ErrInvalid for a challenge the store must not accept.
func (c PasskeyChallenge) Validate() error {
	switch {
	case !c.Purpose.Valid() || len(c.TokenHash) != TokenHashLen:
		return Invalid("challenge", "a known purpose and a 32-byte hash are required")
	case len(c.SessionData) == 0:
		return Invalid("challenge", "session data is required")
	case c.CreatedAt.IsZero() || c.ExpiresAt.IsZero():
		return Invalid("challenge", "created_at and expires_at are required")
	}
	return nil
}
