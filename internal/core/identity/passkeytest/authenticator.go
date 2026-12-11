// Package passkeytest is a software WebAuthn authenticator for tests: it
// answers the options of a passkey ceremony the way a browser returns them,
// so tests exercise the real ceremony code and the library's verification
// instead of a mock of it.
package passkeytest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/fxamacker/cbor/v2"
	"github.com/stretchr/testify/require"
)

// Authenticator is a software WebAuthn authenticator (ES256, "none"
// attestation).
type Authenticator struct {
	t   *testing.T
	key *ecdsa.PrivateKey
	// CredentialID is the credential's ID, chosen at random.
	CredentialID []byte
	// UserHandle is the user handle the registration options named.
	UserHandle []byte
	// SignCount is the counter the next response reports.
	SignCount uint32
	// Origin and RelyingParty are what the authenticator signs into every
	// response; tests change them to simulate a phishing site.
	Origin       string
	RelyingParty string
	// UserVerified and UserPresent are the flags it sets.
	UserVerified, UserPresent bool
	// BackupEligible is the BE flag.
	BackupEligible bool
	// CountUp makes the counter advance with every assertion; without it the
	// authenticator reports 0, like many platform authenticators.
	CountUp bool
}

// New returns an authenticator that answers for origin and the relying party
// ID relyingParty, with user presence and verification set and a counter
// that advances.
func New(t *testing.T, origin, relyingParty string) *Authenticator {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	id := make([]byte, 32)
	_, err = rand.Read(id)
	require.NoError(t, err)
	return &Authenticator{
		t: t, key: key, CredentialID: id, Origin: origin, RelyingParty: relyingParty,
		UserVerified: true, UserPresent: true, CountUp: true,
	}
}

var b64 = base64.RawURLEncoding

const (
	flagUserPresent    = 0x01
	flagUserVerified   = 0x04
	flagBackupEligible = 0x08
	flagAttested       = 0x40
)

// CreationOptions is the part of the registration options the
// authenticator reads.
type CreationOptions struct {
	PublicKey struct {
		Challenge string `json:"challenge"`
		User      struct {
			ID string `json:"id"`
		} `json:"user"`
		AuthenticatorSelection struct {
			ResidentKey      string `json:"residentKey"`
			UserVerification string `json:"userVerification"`
		} `json:"authenticatorSelection"`
		ExcludeCredentials []struct {
			ID string `json:"id"`
		} `json:"excludeCredentials"`
		Timeout int `json:"timeout"`
	} `json:"publicKey"`
}

// RequestOptions is the part of the sign-in options the authenticator reads.
type RequestOptions struct {
	PublicKey struct {
		Challenge        string `json:"challenge"`
		UserVerification string `json:"userVerification"`
		AllowCredentials []struct {
			ID string `json:"id"`
		} `json:"allowCredentials"`
	} `json:"publicKey"`
}

// DecodeOptions parses ceremony options JSON.
func DecodeOptions[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var out T
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func (a *Authenticator) flags(attested bool) byte {
	var bits byte
	if a.UserPresent {
		bits |= flagUserPresent
	}
	if a.UserVerified {
		bits |= flagUserVerified
	}
	if a.BackupEligible {
		bits |= flagBackupEligible
	}
	if attested {
		bits |= flagAttested
	}
	return bits
}

func (a *Authenticator) clientData(kind, challenge string) []byte {
	raw, err := json.Marshal(map[string]any{"type": kind, "challenge": challenge, "origin": a.Origin, "crossOrigin": false})
	require.NoError(a.t, err)
	return raw
}

func (a *Authenticator) header(attested bool) []byte {
	rpHash := sha256.Sum256([]byte(a.RelyingParty))
	out := append([]byte{}, rpHash[:]...)
	out = append(out, a.flags(attested))
	var counter [4]byte
	binary.BigEndian.PutUint32(counter[:], a.SignCount)
	return append(out, counter[:]...)
}

func (a *Authenticator) coseKey() []byte {
	public, err := a.key.PublicKey.ECDH()
	require.NoError(a.t, err)
	point := public.Bytes() // 0x04 || X || Y
	x, y := point[1:33], point[33:65]
	raw, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: x, -3: y})
	require.NoError(a.t, err)
	return raw
}

// Create answers a registration ceremony's options with a new credential.
func (a *Authenticator) Create(options []byte) []byte {
	a.t.Helper()
	opts := DecodeOptions[CreationOptions](a.t, options)
	handle, err := b64.DecodeString(opts.PublicKey.User.ID)
	require.NoError(a.t, err)
	a.UserHandle = handle
	authData := a.header(true)
	authData = append(authData, make([]byte, 16)...) // AAGUID
	var idLen [2]byte
	binary.BigEndian.PutUint16(idLen[:], uint16(len(a.CredentialID))) //nolint:gosec // G115: 32 bytes.
	authData = append(authData, idLen[:]...)
	authData = append(authData, a.CredentialID...)
	authData = append(authData, a.coseKey()...)
	attestation, err := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": authData})
	require.NoError(a.t, err)
	body, err := json.Marshal(map[string]any{
		"id": b64.EncodeToString(a.CredentialID), "rawId": b64.EncodeToString(a.CredentialID), "type": "public-key",
		"authenticatorAttachment": "platform", "clientExtensionResults": map[string]any{},
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(a.clientData("webauthn.create", opts.PublicKey.Challenge)),
			"attestationObject": b64.EncodeToString(attestation),
			"transports":        []string{"internal"},
		},
	})
	require.NoError(a.t, err)
	return body
}

// Get answers an assertion ceremony's options.
func (a *Authenticator) Get(options []byte) []byte {
	a.t.Helper()
	opts := DecodeOptions[RequestOptions](a.t, options)
	return a.Assert(opts.PublicKey.Challenge, a.UserHandle)
}

// Assert signs challenge, naming UserHandle as the user.
func (a *Authenticator) Assert(challenge string, userHandle []byte) []byte {
	a.t.Helper()
	if a.CountUp {
		a.SignCount++
	}
	return a.sign(challenge, userHandle)
}

// sign builds an assertion with the current counter.
func (a *Authenticator) sign(challenge string, userHandle []byte) []byte {
	a.t.Helper()
	authData := a.header(false)
	clientData := a.clientData("webauthn.get", challenge)
	clientHash := sha256.Sum256(clientData)
	digest := sha256.Sum256(append(append([]byte{}, authData...), clientHash[:]...))
	signature, err := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	require.NoError(a.t, err)
	response := map[string]any{
		"clientDataJSON": b64.EncodeToString(clientData), "authenticatorData": b64.EncodeToString(authData),
		"signature": b64.EncodeToString(signature),
	}
	if userHandle != nil {
		response["UserHandle"] = b64.EncodeToString(userHandle)
	}
	body, err := json.Marshal(map[string]any{
		"id": b64.EncodeToString(a.CredentialID), "rawId": b64.EncodeToString(a.CredentialID), "type": "public-key",
		"clientExtensionResults": map[string]any{}, "response": response,
	})
	require.NoError(a.t, err)
	return body
}

// ChallengeOf extracts the challenge from request options.
func ChallengeOf(t *testing.T, options []byte) string {
	t.Helper()
	return DecodeOptions[RequestOptions](t, options).PublicKey.Challenge
}
