package credential

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Params are Argon2id cost parameters.
type Params struct {
	// Memory is the memory cost in KiB.
	Memory uint32
	// Time is the number of passes.
	Time uint32
	// Threads is the degree of parallelism.
	Threads uint8
}

// DefaultParams are the OWASP-recommended Argon2id parameters (m=19456 KiB,
// t=2, p=1).
var DefaultParams = Params{Memory: 19456, Time: 2, Threads: 1}

const (
	saltLen = 16
	hashLen = 32

	// Bounds applied when parsing stored hashes, so a corrupt or hostile row
	// cannot make verification arbitrarily expensive.
	maxMemory  = 256 * 1024
	maxTime    = 10
	maxThreads = 16
	minSaltLen = 8
	maxSaltLen = 64
	minHashLen = 16
	maxHashLen = 64
)

var b64 = base64.RawStdEncoding

// errMalformedHash reports a stored hash that is not a supported PHC string.
var errMalformedHash = errors.New("credential: malformed argon2id hash")

func (p Params) valid() bool {
	return p.Time >= 1 && p.Time <= maxTime && p.Threads >= 1 && p.Threads <= maxThreads &&
		p.Memory >= 8*uint32(p.Threads) && p.Memory <= maxMemory
}

// hashArgon2id returns the Argon2id hash of secret in PHC string format:
// $argon2id$v=19$m=<KiB>,t=<passes>,p=<threads>$<salt>$<hash> (unpadded
// standard base64).
func hashArgon2id(secret []byte, params Params, r io.Reader) (string, error) {
	if !params.valid() {
		return "", fmt.Errorf("credential: invalid argon2id parameters m=%d t=%d p=%d", params.Memory, params.Time, params.Threads)
	}
	if r == nil {
		r = rand.Reader
	}
	salt := make([]byte, saltLen)
	if _, err := io.ReadFull(r, salt); err != nil {
		return "", fmt.Errorf("credential: salt: %w", err)
	}
	sum := argon2.IDKey(secret, salt, params.Time, params.Memory, params.Threads, hashLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, params.Memory, params.Time, params.Threads, b64.EncodeToString(salt), b64.EncodeToString(sum)), nil
}

// verifyArgon2id reports whether secret matches encoded, comparing in constant
// time. It fails with errMalformedHash for unsupported strings.
func verifyArgon2id(encoded string, secret []byte) (bool, error) {
	p, salt, want, err := parseHash(encoded)
	if err != nil {
		return false, err
	}
	got := argon2.IDKey(secret, salt, p.Time, p.Memory, p.Threads, uint32(len(want))) //nolint:gosec // G115: len(want) <= maxHashLen
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

func parseHash(encoded string) (params Params, salt, sum []byte, err error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v="+strconv.Itoa(argon2.Version) {
		return Params{}, nil, nil, errMalformedHash
	}
	params, ok := parseParams(parts[3])
	if !ok {
		return Params{}, nil, nil, errMalformedHash
	}
	salt, okSalt := decodeBounded(parts[4], minSaltLen, maxSaltLen)
	sum, okSum := decodeBounded(parts[5], minHashLen, maxHashLen)
	if !okSalt || !okSum {
		return Params{}, nil, nil, errMalformedHash
	}
	return params, salt, sum, nil
}

func parseParams(s string) (Params, bool) {
	var params Params
	for _, kv := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return Params{}, false
		}
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return Params{}, false
		}
		switch k {
		case "m":
			params.Memory = uint32(n)
		case "t":
			params.Time = uint32(n)
		case "p":
			if n > maxThreads {
				return Params{}, false
			}
			params.Threads = uint8(n)
		default:
			return Params{}, false
		}
	}
	return params, params.valid()
}

func decodeBounded(s string, minLen, maxLen int) ([]byte, bool) {
	b, err := b64.DecodeString(s)
	if err != nil || len(b) < minLen || len(b) > maxLen {
		return nil, false
	}
	return b, true
}

// hasher hashes and verifies secrets; the Service swaps it in tests to observe
// verification work.
type hasher interface {
	hash(secret []byte) (string, error)
	verify(encoded string, secret []byte) (bool, error)
}

type argonHasher struct {
	params Params
	rand   io.Reader
}

func (a argonHasher) hash(secret []byte) (string, error) {
	return hashArgon2id(secret, a.params, a.rand)
}

func (argonHasher) verify(encoded string, secret []byte) (bool, error) {
	return verifyArgon2id(encoded, secret)
}

// HashSecret returns the Argon2id PHC string of secret under p with a fresh
// random salt. It is the one Argon2id implementation of the Mail Core:
// console passwords (internal/core/identity) use it too.
func HashSecret(secret []byte, p Params) (string, error) { return hashArgon2id(secret, p, nil) }

// VerifySecret reports whether secret matches a PHC string made by
// HashSecret, comparing in constant time. A string that is not a supported
// Argon2id PHC string (or whose parameters are out of bounds) is an error.
func VerifySecret(encoded string, secret []byte) (bool, error) {
	return verifyArgon2id(encoded, secret)
}
