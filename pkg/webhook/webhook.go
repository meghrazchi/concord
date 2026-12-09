// Package webhook signs and verifies Concord webhook deliveries.
//
// Every delivery carries the header
//
//	X-Concord-Signature: t=<unix seconds>,v1=<hex HMAC-SHA256(secret, t + "." + body)>
//
// During secret rotation the header holds several v1 values; a delivery is
// authentic when any one of them matches. Verify compares in constant time and
// rejects timestamps outside a tolerance (default five minutes) to stop replay.
// Delivery is at least once: de-duplicate with the X-Concord-Event-Id header.
//
// The package depends only on the standard library and never logs secrets or
// payloads.
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

const (
	// SignatureHeader is the HTTP header that carries the signature.
	SignatureHeader = "X-Concord-Signature"
	// EventIDHeader is the HTTP header that carries the unique event ID.
	EventIDHeader = "X-Concord-Event-Id"
	// DefaultTolerance is the maximum clock distance accepted by Verify when
	// the caller passes a non-positive tolerance.
	DefaultTolerance = 5 * time.Minute

	maxHeaderLen    = 2048
	maxSignatures   = 8
	signatureHexLen = sha256.Size * 2
)

// Typed verification failures. Compare with errors.Is.
var (
	// ErrNoSecret is returned when the signing secret is empty.
	ErrNoSecret = errors.New("webhook: empty signing secret")
	// ErrMissingHeader is returned when the signature header is absent.
	ErrMissingHeader = errors.New("webhook: missing signature header")
	// ErrMalformedHeader is returned when the signature header cannot be parsed.
	ErrMalformedHeader = errors.New("webhook: malformed signature header")
	// ErrTimestampExpired is returned when the timestamp is older than the tolerance.
	ErrTimestampExpired = errors.New("webhook: timestamp outside tolerance (too old)")
	// ErrTimestampFuture is returned when the timestamp is further ahead than the tolerance.
	ErrTimestampFuture = errors.New("webhook: timestamp outside tolerance (in the future)")
	// ErrSignatureMismatch is returned when no v1 signature matches the body.
	ErrSignatureMismatch = errors.New("webhook: signature mismatch")
)

// Header is a parsed X-Concord-Signature value.
type Header struct {
	// Timestamp is the signing time as Unix seconds.
	Timestamp int64
	// Signatures are the decoded v1 HMAC values, in header order.
	Signatures [][]byte
}

// ParseHeader parses "t=<unix>,v1=<hex>[,v1=<hex>...]". Unknown keys are
// ignored for forward compatibility. It returns ErrMalformedHeader (wrapped
// with detail) for anything else, and never panics.
func ParseHeader(header string) (Header, error) {
	var parsed Header
	header = strings.TrimSpace(header)
	if header == "" {
		return parsed, ErrMissingHeader
	}
	if len(header) > maxHeaderLen {
		return parsed, wrapMalformed("header too long")
	}
	haveT := false
	for part := range strings.SplitSeq(header, ",") {
		key, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return Header{}, wrapMalformed("element without '='")
		}
		if err := parsed.add(key, val, &haveT); err != nil {
			return Header{}, err
		}
	}
	if !haveT {
		return Header{}, wrapMalformed("missing timestamp")
	}
	if len(parsed.Signatures) == 0 {
		return Header{}, wrapMalformed("missing v1 signature")
	}
	return parsed, nil
}

// add records one key=value element of the header.
func (h *Header) add(key, val string, haveT *bool) error {
	switch key {
	case "t":
		if *haveT {
			return wrapMalformed("duplicate timestamp")
		}
		ts, err := strconv.ParseInt(val, 10, 64)
		if err != nil || ts < 0 {
			return wrapMalformed("invalid timestamp")
		}
		h.Timestamp, *haveT = ts, true
	case "v1":
		if len(val) != signatureHexLen {
			return wrapMalformed("invalid v1 length")
		}
		sig, err := hex.DecodeString(val)
		if err != nil {
			return wrapMalformed("invalid v1 encoding")
		}
		if len(h.Signatures) >= maxSignatures {
			return wrapMalformed("too many v1 values")
		}
		h.Signatures = append(h.Signatures, sig)
	}
	return nil
}

type malformedError string

func (e malformedError) Error() string        { return "webhook: malformed signature header: " + string(e) }
func (e malformedError) Is(target error) bool { return target == ErrMalformedHeader }

func wrapMalformed(detail string) error { return malformedError(detail) }

func mac(secret []byte, ts int64, body []byte) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(strconv.FormatInt(ts, 10)))
	m.Write([]byte{'.'})
	m.Write(body)
	return m.Sum(nil)
}

// Sign returns the X-Concord-Signature value for body signed at t. It is the
// helper receivers use in tests and the exact algorithm the platform applies.
func Sign(secret, body []byte, t time.Time) string {
	ts := t.Unix()
	return "t=" + strconv.FormatInt(ts, 10) + ",v1=" + hex.EncodeToString(mac(secret, ts, body))
}

// Verify checks header against body using secret. now is the receiver's
// current time; tolerance is the accepted distance between now and the signed
// timestamp in either direction (DefaultTolerance when <= 0). body must be the
// raw bytes received, before any JSON decoding.
//
// It returns nil when the delivery is authentic, otherwise one of the typed
// errors in this package.
func Verify(secret []byte, header string, body []byte, now time.Time, tolerance time.Duration) error {
	if len(secret) == 0 {
		return ErrNoSecret
	}
	parsed, err := ParseHeader(header)
	if err != nil {
		return err
	}
	if tolerance <= 0 {
		tolerance = DefaultTolerance
	}
	signed := time.Unix(parsed.Timestamp, 0)
	switch {
	case now.Sub(signed) > tolerance:
		return ErrTimestampExpired
	case signed.Sub(now) > tolerance:
		return ErrTimestampFuture
	}
	want := mac(secret, parsed.Timestamp, body)
	match := 0
	// Check every candidate so timing does not reveal which one matched.
	for _, sig := range parsed.Signatures {
		if hmac.Equal(sig, want) {
			match = 1
		}
	}
	if match == 0 {
		return ErrSignatureMismatch
	}
	return nil
}
