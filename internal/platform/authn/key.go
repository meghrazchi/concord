// Package authn implements the Concord credential key format and the bearer
// token extraction shared by every adapter.
//
// A key looks like
//
//	concord_<kind>_<keyid>_<secret>
//
// where kind is live, test, smtp or mcp; keyid is 12 lowercase base32
// characters (RFC 4648 alphabet a-z2-7) that identify the credential and are
// safe to display and log; and secret is 32 random bytes encoded as 52
// lowercase base32 characters without padding. The typed prefix lets secret
// scanners recognize leaked keys (docs/API.md §1, security skill §3).
//
// The Mail Core stores only a hash of the secret; this package never hashes or
// compares secrets itself (that is the credential use case's job).
package authn

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
)

// Kind is the credential kind encoded in the key prefix.
type Kind string

// Key kinds.
const (
	KindLive Kind = "live"
	KindTest Kind = "test"
	KindSMTP Kind = "smtp"
	KindMCP  Kind = "mcp"
)

// Valid reports whether k is a known kind.
func (k Kind) Valid() bool {
	switch k {
	case KindLive, KindTest, KindSMTP, KindMCP:
		return true
	default:
		return false
	}
}

const (
	// KeyPrefix starts every key.
	KeyPrefix = "concord_"
	// KeyIDLen is the length of the key id in characters.
	KeyIDLen = 12
	// SecretBytes is the number of random bytes in the secret.
	SecretBytes = 32
	// SecretLen is the length of the encoded secret in characters.
	SecretLen = 52
	// maxKeyLen bounds the input size Parse looks at.
	maxKeyLen = len(KeyPrefix) + 4 + 1 + KeyIDLen + 1 + SecretLen
)

const alphabet = "abcdefghijklmnopqrstuvwxyz234567"

var encoding = base32.NewEncoding(alphabet).WithPadding(base32.NoPadding)

// ErrMalformedKey is returned by Parse for any input that is not a well-formed
// key. The error never includes the input.
var ErrMalformedKey = errors.New("authn: malformed credential key")

// ErrInvalidKind is returned by Generate for an unknown kind.
var ErrInvalidKind = errors.New("authn: invalid credential kind")

// Key is a parsed credential key. Its String and LogValue methods never
// reveal the secret; use Reveal only to show the key to its owner once.
type Key struct {
	kind   Kind
	keyID  string
	secret [SecretBytes]byte
}

// Kind returns the key kind.
func (k Key) Kind() Kind { return k.kind }

// KeyID returns the 12-character key id used to look the credential up.
func (k Key) KeyID() string { return k.keyID }

// Secret returns a copy of the 32 secret bytes, for hashing.
func (k Key) Secret() []byte {
	s := k.secret
	return s[:]
}

// Prefix returns "concord_<kind>_<keyid>", the non-secret part used for
// display, lookup and as the SMTP username.
func (k Key) Prefix() string { return Prefix(k.kind, k.keyID) }

// Reveal returns the full key including the secret. Call it only to hand the
// key to its owner at creation time.
func (k Key) Reveal() string {
	return k.Prefix() + "_" + encoding.EncodeToString(k.secret[:])
}

// String returns the prefix followed by a redaction marker.
func (k Key) String() string { return k.Prefix() + "_********" }

// LogValue implements slog.LogValuer without the secret.
func (k Key) LogValue() slog.Value { return slog.StringValue(k.String()) }

// Format implements fmt.Formatter so that every verb (%v, %+v, %#v, %s, %q)
// prints the redacted form.
func (k Key) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, k.String()); err != nil {
		return // fmt.Formatter cannot report errors; the caller's writer already failed.
	}
}

// Prefix returns "concord_<kind>_<keyid>".
func Prefix(kind Kind, keyID string) string {
	return KeyPrefix + string(kind) + "_" + keyID
}

// Generate returns a new random key of kind using crypto/rand.
func Generate(kind Kind) (Key, error) { return generateFrom(rand.Reader, kind) }

func generateFrom(random io.Reader, kind Kind) (Key, error) {
	if !kind.Valid() {
		return Key{}, ErrInvalidKind
	}
	var raw [KeyIDLen + SecretBytes]byte
	if _, err := io.ReadFull(random, raw[:]); err != nil {
		return Key{}, fmt.Errorf("authn: reading randomness: %w", err)
	}
	id := make([]byte, KeyIDLen)
	for i := range id {
		// 256 is a multiple of 32, so masking is unbiased.
		id[i] = alphabet[raw[i]&31]
	}
	k := Key{kind: kind, keyID: string(id)}
	copy(k.secret[:], raw[KeyIDLen:])
	return k, nil
}

// Parse strictly parses a full key. It rejects surrounding whitespace, upper
// case, padding, unknown kinds, wrong lengths and non-canonical encodings.
// The secret part is validated without data-dependent branches, so the time
// taken does not depend on which secret character is wrong.
func Parse(raw string) (Key, error) {
	if len(raw) > maxKeyLen || !strings.HasPrefix(raw, KeyPrefix) {
		return Key{}, ErrMalformedKey
	}
	rest := raw[len(KeyPrefix):]
	kindStr, rest, ok := strings.Cut(rest, "_")
	if !ok {
		return Key{}, ErrMalformedKey
	}
	kind := Kind(kindStr)
	if !kind.Valid() {
		return Key{}, ErrMalformedKey
	}
	if len(rest) != KeyIDLen+1+SecretLen || rest[KeyIDLen] != '_' {
		return Key{}, ErrMalformedKey
	}
	keyID, secret := rest[:KeyIDLen], rest[KeyIDLen+1:]
	if !validChars(keyID) {
		return Key{}, ErrMalformedKey
	}
	if !validChars(secret) {
		return Key{}, ErrMalformedKey
	}
	k := Key{kind: kind, keyID: keyID}
	n, err := encoding.Decode(k.secret[:], []byte(secret))
	if err != nil || n != SecretBytes {
		return Key{}, ErrMalformedKey
	}
	// 52 characters carry 260 bits, so 4 trailing bits must be zero: only the
	// canonical encoding is accepted (one key, one spelling).
	if subtle.ConstantTimeCompare([]byte(encoding.EncodeToString(k.secret[:])), []byte(secret)) != 1 {
		return Key{}, ErrMalformedKey
	}
	return k, nil
}

// ParsePrefix parses "concord_<kind>_<keyid>" (for example an SMTP username).
func ParsePrefix(prefix string) (Kind, string, error) {
	if len(prefix) > maxKeyLen || !strings.HasPrefix(prefix, KeyPrefix) {
		return "", "", ErrMalformedKey
	}
	kindStr, keyID, ok := strings.Cut(prefix[len(KeyPrefix):], "_")
	kind := Kind(kindStr)
	if !ok || !kind.Valid() || len(keyID) != KeyIDLen || !validChars(keyID) {
		return "", "", ErrMalformedKey
	}
	return kind, keyID, nil
}

// invalidChar[c] is 1 for bytes outside the alphabet.
var invalidChar = func() (t [256]byte) {
	for i := range t {
		t[i] = 1
	}
	for i := range len(alphabet) {
		t[alphabet[i]] = 0
	}
	return t
}()

// validChars reports whether every byte of s is in the alphabet. It inspects
// every byte through a table lookup, without an early exit.
func validChars(s string) bool {
	var bad byte
	for i := range len(s) {
		bad |= invalidChar[s[i]]
	}
	return bad == 0
}
