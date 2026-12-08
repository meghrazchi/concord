package authn

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
)

// OAuth 2.1 tokens (docs/MCP_AND_TOOLS.md §6). The authorization server in
// the Mail Core issues three kinds of opaque bearer strings:
//
//	concord_oat_<43 base64url characters>   access token (1 h)
//	concord_ort_<43 base64url characters>   refresh token (rotated on use)
//	concord_oac_<43 base64url characters>   authorization code (60 s, single use)
//
// Each carries 32 random bytes in unpadded base64url. Only the SHA-256 of
// the random bytes is stored, so the strings are never recoverable from the
// database. The typed prefixes let secret scanners recognize leaked tokens
// and keep a token of one kind from ever being accepted as another; they
// never collide with credential keys (Parse rejects them: "oat", "ort" and
// "oac" are not key kinds).

// OAuthKind is the kind of an OAuth token, which is also its prefix.
type OAuthKind string

// OAuth token kinds.
const (
	OAuthAccess  OAuthKind = "concord_oat_"
	OAuthRefresh OAuthKind = "concord_ort_"
	OAuthCode    OAuthKind = "concord_oac_"
)

const (
	oauthRandomBytes = 32
	oauthEncodedLen  = 43 // base64.RawURLEncoding.EncodedLen(32)
	// OAuthHashLen is the length of the stored hash of an OAuth token.
	OAuthHashLen = sha256.Size
)

// oauthEncoding rejects non-canonical encodings (set padding bits), so
// exactly one string spells each token.
var oauthEncoding = base64.RawURLEncoding.Strict()

// ErrMalformedOAuthToken is returned by ParseOAuthToken for anything that is
// not a well-formed token of the requested kind. It never includes the
// input.
var ErrMalformedOAuthToken = errors.New("authn: malformed oauth token")

func (k OAuthKind) valid() bool {
	return k == OAuthAccess || k == OAuthRefresh || k == OAuthCode
}

// NewOAuthToken returns a fresh token of kind read from r (crypto/rand when
// nil) and the SHA-256 of its random bytes, the only value to store.
func NewOAuthToken(kind OAuthKind, r io.Reader) (token string, hash []byte, err error) {
	if !kind.valid() {
		return "", nil, fmt.Errorf("authn: unknown oauth token kind %q", string(kind))
	}
	if r == nil {
		r = rand.Reader
	}
	var raw [oauthRandomBytes]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		return "", nil, fmt.Errorf("authn: oauth token randomness: %w", err)
	}
	sum := sha256.Sum256(raw[:])
	return string(kind) + oauthEncoding.EncodeToString(raw[:]), sum[:], nil
}

// ParseOAuthToken validates a token of kind and returns the SHA-256 of its
// random bytes. Another kind, a wrong length or a non-canonical encoding is
// ErrMalformedOAuthToken.
func ParseOAuthToken(kind OAuthKind, s string) ([]byte, error) {
	if !kind.valid() {
		return nil, ErrMalformedOAuthToken
	}
	rest, ok := strings.CutPrefix(s, string(kind))
	if !ok || len(rest) != oauthEncodedLen {
		return nil, ErrMalformedOAuthToken
	}
	raw, err := oauthEncoding.DecodeString(rest)
	if err != nil || len(raw) != oauthRandomBytes {
		return nil, ErrMalformedOAuthToken
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

// IsOAuthAccessToken reports whether s is shaped like an OAuth access token
// (prefix only; ParseOAuthToken validates it). Adapters use it to route a
// bearer to the right check without parsing it twice.
func IsOAuthAccessToken(s string) bool { return strings.HasPrefix(s, string(OAuthAccess)) }

// IsOAuthToken reports whether s carries the prefix of any OAuth token kind
// (access, refresh or code).
func IsOAuthToken(s string) bool {
	return IsOAuthAccessToken(s) || strings.HasPrefix(s, string(OAuthRefresh)) || strings.HasPrefix(s, string(OAuthCode))
}

// ValidBearer reports whether s is a well-formed credential key or OAuth
// access token, so garbage never reaches the Mail Core.
func ValidBearer(s string) bool {
	if IsOAuthAccessToken(s) {
		_, err := ParseOAuthToken(OAuthAccess, s)
		return err == nil
	}
	_, err := Parse(s)
	return err == nil
}
