package identity

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"strings"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Kind is the kind of an opaque identity token. Each kind has its own
// prefix, so a token of one kind is never accepted as another and secret
// scanners can recognize leaked session cookies.
type Kind string

// Token kinds. The value is the prefix, followed by 43 characters of
// unpadded base64url encoding 32 random bytes.
const (
	KindSession         Kind = "cses_"
	KindVerifyEmail     Kind = "cver_"
	KindResetPass       Kind = "crst_"
	KindMFALogin        Kind = "cmfa_"
	KindInvitation      Kind = "cinv_"
	KindPasskeyCeremony Kind = "cpkc_"
	KindSSOState        Kind = "csso_"
	tokenRandomBytes         = 32
	tokenEncodedLen          = 43 // base64.RawURLEncoding.EncodedLen(32)
)

// strict rejects non-canonical encodings (set padding bits), so exactly one
// string maps to each token.
var tokenEncoding = base64.RawURLEncoding.Strict()

// NewToken returns a fresh token of kind and the SHA-256 of its random
// bytes, the only value that is stored.
func NewToken(kind Kind, r io.Reader) (token string, hash []byte, err error) {
	var raw [tokenRandomBytes]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		return "", nil, fmt.Errorf("identity: token randomness: %w", err)
	}
	sum := sha256.Sum256(raw[:])
	return string(kind) + tokenEncoding.EncodeToString(raw[:]), sum[:], nil
}

// ParseToken validates a token of kind and returns the SHA-256 of its random
// bytes. Anything else (another kind, a wrong length, a non-canonical or
// non-base64url encoding) is model.ErrInvalid. It never echoes the input.
func ParseToken(kind Kind, s string) ([]byte, error) {
	rest, ok := strings.CutPrefix(s, string(kind))
	if !ok || len(rest) != tokenEncodedLen {
		return nil, model.Invalid("token", "is malformed")
	}
	raw, err := tokenEncoding.DecodeString(rest)
	if err != nil || len(raw) != tokenRandomBytes {
		return nil, model.Invalid("token", "is malformed")
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

// Recovery codes: RecoveryCodeCount codes of 10 Crockford base32 characters
// (50 bits), shown as "xxxxx-xxxxx". High entropy makes a plain SHA-256 of
// the normalized code a safe stored form.
const (
	RecoveryCodeCount = 10
	recoveryCodeChars = 10
	crockford         = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
)

// newRecoveryCode returns a code and its hash.
func newRecoveryCode(r io.Reader) (code string, hash []byte, err error) {
	var raw [recoveryCodeChars]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		return "", nil, fmt.Errorf("identity: recovery code randomness: %w", err)
	}
	var b strings.Builder
	for i, v := range raw {
		if i == recoveryCodeChars/2 {
			b.WriteByte('-')
		}
		b.WriteByte(crockford[v&31])
	}
	code = strings.ToLower(b.String())
	h, err := ParseRecoveryCode(code)
	return code, h, err
}

// ParseRecoveryCode normalizes a recovery code (case-insensitive, hyphens
// and spaces ignored, Crockford's I/L read as 1 and O as 0) and returns its
// SHA-256. Anything that is not 10 Crockford characters is
// model.ErrInvalid.
func ParseRecoveryCode(s string) ([]byte, error) {
	if len(s) > 32 {
		return nil, model.Invalid("code", "is malformed")
	}
	var norm [recoveryCodeChars]byte
	n := 0
	for i := range len(s) {
		char := s[i]
		switch {
		case char == '-' || char == ' ':
			continue
		case char >= 'a' && char <= 'z':
			char -= 'a' - 'A'
		}
		switch char {
		case 'I', 'L':
			char = '1'
		case 'O':
			char = '0'
		}
		if !strings.ContainsRune(crockford, rune(char)) || n == recoveryCodeChars {
			return nil, model.Invalid("code", "is malformed")
		}
		norm[n] = char
		n++
	}
	if n != recoveryCodeChars {
		return nil, model.Invalid("code", "is malformed")
	}
	sum := sha256.Sum256(append([]byte("concord.recovery:"), norm[:]...))
	return sum[:], nil
}
