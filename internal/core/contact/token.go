package contact

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// ConfirmTokenTTL is how long the link of a double opt-in confirmation
// stays valid.
const ConfirmTokenTTL = 7 * 24 * time.Hour

// MaxConfirmTokenBytes bounds a token accepted from a request; every valid
// token is confirmTokenLen long.
const MaxConfirmTokenBytes = 256

// maxExpiryUnix bounds the expiry read from a token (the year 36812), so
// the conversion to a signed time cannot overflow.
const maxExpiryUnix = 1 << 40

const (
	confirmPurpose  = "contact-confirm-v1"
	confirmVersion  = byte(1)
	confirmBodySize = 1 + 16 + 16 + 8
	confirmMACSize  = 32
)

var confirmEncoding = base64.RawURLEncoding.Strict()

// ErrInvalidConfirmToken reports a token that is malformed, forged, expired
// or sealed by a dropped secret. It matches model.ErrNotFound, so a caller
// cannot tell a forged token from a stale one.
var ErrInvalidConfirmToken = fmt.Errorf("contact: unknown confirmation token: %w", model.ErrNotFound)

// Signer authenticates data with a rotating keyring; implemented by
// *unsubscribe.Codec.
type Signer interface {
	// Sign returns the MAC of data for purpose under the newest secret.
	Sign(purpose string, data []byte) []byte
	// Verify reports whether mac authenticates data for purpose under any
	// secret.
	Verify(purpose string, data, mac []byte) bool
}

// ConfirmToken is what a confirmation link names.
type ConfirmToken struct {
	// OrgID is the organization that owns the contact.
	OrgID model.OrgID
	// ContactID is the contact that confirms.
	ContactID model.ContactID
	// Expires is when the link stops working.
	Expires time.Time
}

// ConfirmCodec seals and opens double opt-in confirmation tokens:
//
//	token = base64url(version[1] || org uuid[16] || contact uuid[16] || expiry unix[8] || HMAC[32])
//
// The token holds no address: a link is seen by mail scanners, proxies and
// access logs.
type ConfirmCodec struct{ signer Signer }

// NewConfirmCodec returns a codec over signer.
func NewConfirmCodec(signer Signer) (*ConfirmCodec, error) {
	if signer == nil {
		return nil, errors.New("contact: a signer is required")
	}
	return &ConfirmCodec{signer: signer}, nil
}

// Encode returns the token of t. Errors: model.ErrInvalid for malformed IDs.
func (c *ConfirmCodec) Encode(token ConfirmToken) (string, error) {
	org, err := token.OrgID.UUID()
	if err != nil {
		return "", fmt.Errorf("contact: confirm token: %w", err)
	}
	contactUUID, err := token.ContactID.UUID()
	if err != nil {
		return "", fmt.Errorf("contact: confirm token: %w", err)
	}
	body := make([]byte, 0, confirmBodySize+confirmMACSize)
	body = append(body, confirmVersion)
	body = append(body, org[:]...)
	body = append(body, contactUUID[:]...)
	body = binary.BigEndian.AppendUint64(body, uint64(max(token.Expires.Unix(), 0)))
	body = append(body, c.signer.Sign(confirmPurpose, body)...)
	return confirmEncoding.EncodeToString(body), nil
}

// Decode opens a token at now. Errors: ErrInvalidConfirmToken.
func (c *ConfirmCodec) Decode(text string, now time.Time) (ConfirmToken, error) {
	if len(text) > MaxConfirmTokenBytes {
		return ConfirmToken{}, ErrInvalidConfirmToken
	}
	raw, err := confirmEncoding.DecodeString(text)
	if err != nil || len(raw) != confirmBodySize+confirmMACSize || raw[0] != confirmVersion {
		return ConfirmToken{}, ErrInvalidConfirmToken
	}
	body, mac := raw[:confirmBodySize], raw[confirmBodySize:]
	if !c.signer.Verify(confirmPurpose, body, mac) {
		return ConfirmToken{}, ErrInvalidConfirmToken
	}
	var org, contactUUID model.UUID
	copy(org[:], body[1:17])
	copy(contactUUID[:], body[17:33])
	expiry := int64(min(binary.BigEndian.Uint64(body[33:41]), maxExpiryUnix))
	token := ConfirmToken{
		OrgID: model.NewOrgID(org), ContactID: model.NewContactID(contactUUID), Expires: time.Unix(expiry, 0).UTC(),
	}
	if !now.Before(token.Expires) {
		return ConfirmToken{}, ErrInvalidConfirmToken
	}
	return token, nil
}
