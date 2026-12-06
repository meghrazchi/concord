package identity

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: RFC 6238 TOTP uses HMAC-SHA-1, which authenticator apps expect; HMAC-SHA-1 is not broken.
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"time"
)

// TOTP (RFC 6238) with the parameters every authenticator app supports:
// HMAC-SHA-1, 6 digits, 30-second steps. A code is accepted for the
// current step and one step either side (clock drift), and never for a
// step at or before the last accepted one (replay).
const (
	totpSecretBytes = 20
	totpDigits      = 6
	totpPeriod      = 30
	totpSkew        = 1
)

var totpEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// newTOTPSecret returns a fresh 160-bit secret.
func newTOTPSecret(r io.Reader) ([]byte, error) {
	secret := make([]byte, totpSecretBytes)
	if _, err := io.ReadFull(r, secret); err != nil {
		return nil, fmt.Errorf("identity: totp randomness: %w", err)
	}
	return secret, nil
}

// totpStep is the RFC 6238 time step of t.
func totpStep(t time.Time) int64 { return t.Unix() / totpPeriod }

// totpCode is the RFC 4226 HOTP value of secret at counter step.
func totpCode(secret []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step)) //nolint:gosec // G115: steps are positive Unix times / 30.
	mac := hmac.New(sha1.New, secret)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", totpDigits, v%1_000_000)
}

// verifyTOTP checks code against the steps around now and returns the
// matching step. Every candidate is compared in constant time, and all are
// computed whatever the outcome, so timing reveals nothing. A step at or
// before lastStep never matches.
func verifyTOTP(secret []byte, code string, now time.Time, lastStep int64) (int64, bool) {
	if len(code) != totpDigits {
		return 0, false
	}
	cur := totpStep(now)
	var match int64
	found := 0
	for d := int64(-totpSkew); d <= totpSkew; d++ {
		step := cur + d
		eq := subtle.ConstantTimeCompare([]byte(totpCode(secret, step)), []byte(code))
		fresh := 0
		if step > lastStep {
			fresh = 1
		}
		if eq&fresh == 1 && found == 0 {
			match, found = step, 1
		}
	}
	return match, found == 1
}

// totpURI is the otpauth:// URI an authenticator app scans.
func totpURI(issuer, account string, secret []byte) string {
	v := url.Values{}
	v.Set("secret", totpEncoding.EncodeToString(secret))
	v.Set("issuer", issuer)
	v.Set("algorithm", "SHA1")
	v.Set("digits", strconv.Itoa(totpDigits))
	v.Set("period", strconv.Itoa(totpPeriod))
	label := url.PathEscape(issuer + ":" + account)
	return "otpauth://totp/" + label + "?" + v.Encode()
}
