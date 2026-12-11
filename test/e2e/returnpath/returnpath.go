// Package returnpath builds the signed VERP return paths the Mail Core
// attributes bounces by (internal/core/verp), for the end-to-end suite.
//
// The suite is an outside client of the core and may not import
// internal/core, so it restates the token layout here. The restatement is
// pinned to the production codec by a test in internal/core/verp, which
// compares every token this package builds with the codec's own.
package returnpath

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
)

const (
	prefix          = "b"
	domainSeparator = "concord-verp-v1"
	macLength       = 6
	uuidLength      = 16
)

var encoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// LocalPart returns the VERP local part naming one recipient of one message:
// "b" and the base32 of organization UUID, message UUID, recipient position
// and a truncated HMAC-SHA256 under secret.
func LocalPart(secret []byte, organizationUUID, messageUUID [uuidLength]byte, recipientPosition byte) string {
	payload := make([]byte, 0, 2*uuidLength+1+macLength)
	payload = append(payload, organizationUUID[:]...)
	payload = append(payload, messageUUID[:]...)
	payload = append(payload, recipientPosition)
	hash := hmac.New(sha256.New, secret)
	hash.Write([]byte(domainSeparator))
	hash.Write(payload)
	payload = append(payload, hash.Sum(nil)[:macLength]...)
	return prefix + encoding.EncodeToString(payload)
}
