// Package unsubscribe is RFC 8058 one-click unsubscribe in the Mail Core
// (docs/DELIVERABILITY.md §2, gate 10): the tokens of the platform's
// List-Unsubscribe URLs, the headers the delivery path adds to marketing mail
// that carries none of its own, and the use case behind the edge role's
// POST /u/{token}, which suppresses the recipient for the token's stream.
//
// A token names the organization, the message, the recipient's position in
// it and the stream. It never contains an address: the URL is seen by link
// scanners, proxies and access logs. The payload is encrypted and
// authenticated with AES-256-GCM, so a token is unforgeable, reveals neither
// the tenant nor the message, and cannot be enumerated:
//
//	token = base64url(version[1] || iv[12] || AES-256-GCM(enc, iv, payload, ad))
//	payload = org uuid[16] || message uuid[16] || recipient index[1] || stream[1]
//
// The IV is synthetic, the first 12 bytes of HMAC-SHA256(ivKey, version ||
// payload), so the same recipient of the same message always gets the same
// token and no IV is ever reused with a different payload. enc and ivKey are
// derived from each secret of the keyring (CONCORD_UNSUBSCRIBE_SECRETS) with
// HMAC-SHA256 and distinct labels. Like CONCORD_VERP_SECRETS the keyring
// rotates: the first secret seals new tokens and every secret opens, each one
// tried without an early exit, so tokens of mail sent before a rotation keep
// working until their secret is dropped.
package unsubscribe

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/meghrazchi/concord/internal/core/model"
)

// MinSecretBytes is the minimum length of a secret.
const MinSecretBytes = 32

// MaxRecipients is the number of recipient positions a token can name.
const MaxRecipients = 256

// MaxTokenBytes bounds a token accepted from a request; every valid token is
// TokenLen long.
const MaxTokenBytes = 256

const (
	version      byte = 1
	ivBytes           = 12
	tagBytes          = 16
	payloadBytes      = 16 + 16 + 1 + 1
	rawBytes          = 1 + ivBytes + payloadBytes + tagBytes
	// TokenLen is the length of an encoded token.
	TokenLen = (rawBytes*8 + 5) / 6
)

// Stream codes in the payload.
const (
	streamTransactional byte = 1
	streamMarketing     byte = 2
)

const label = "concord-unsubscribe-v1"

var encoding = base64.RawURLEncoding.Strict()

// ErrInvalid reports a token that is not valid for this keyring
// (malformed, truncated, tampered with, or sealed by a secret that is no
// longer in the keyring). It matches model.ErrInvalid.
var ErrInvalid = fmt.Errorf("unsubscribe: invalid token: %w", model.ErrInvalid)

// Token is what an unsubscribe token names.
type Token struct {
	// OrgID is the organization that sent the message.
	OrgID model.OrgID
	// MessageID is the message.
	MessageID model.MessageID
	// Recipient is the recipient's position in model.Message.Recipients.
	Recipient int
	// Stream is the stream the recipient unsubscribes from.
	Stream model.Stream
}

type key struct {
	aead cipher.AEAD
	iv   []byte
	mac  []byte
}

// Codec seals and opens tokens with a keyring.
type Codec struct {
	keys []key
}

func derive(secret []byte, purpose string) []byte {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte(label + "|" + purpose))
	return h.Sum(nil)
}

// New returns a codec; secrets[0] seals new tokens and every secret opens.
// Errors: model.ErrInvalid when there is no secret or one is shorter than
// MinSecretBytes.
func New(secrets ...[]byte) (*Codec, error) {
	if len(secrets) == 0 {
		return nil, model.Invalid("unsubscribe_secrets", "at least one secret is required")
	}
	codec := &Codec{keys: make([]key, 0, len(secrets))}
	for _, secret := range secrets {
		if len(secret) < MinSecretBytes {
			return nil, model.Invalid("unsubscribe_secrets", "every secret must be at least 32 bytes")
		}
		block, err := aes.NewCipher(derive(secret, "enc"))
		if err != nil {
			return nil, fmt.Errorf("unsubscribe: cipher: %w", err)
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, fmt.Errorf("unsubscribe: gcm: %w", err)
		}
		codec.keys = append(codec.keys, key{aead: aead, iv: derive(secret, "iv"), mac: derive(secret, "mac")})
	}
	return codec, nil
}

// ParseSecrets splits a comma-separated keyring
// (CONCORD_UNSUBSCRIBE_SECRETS) and returns a codec over it.
func ParseSecrets(s string) (*Codec, error) {
	var secrets [][]byte
	for part := range strings.SplitSeq(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			secrets = append(secrets, []byte(p))
		}
	}
	return New(secrets...)
}

// Sign returns an HMAC-SHA256 of data under the first secret of the
// keyring, separated by purpose from every other use of the secret (tokens
// of other features, such as the double opt-in confirmation of a contact,
// share the keyring and its rotation).
func (c *Codec) Sign(purpose string, data []byte) []byte {
	return purposeMAC(c.keys[0].mac, purpose, data)
}

// Verify reports whether mac is Sign(purpose, data) under any secret of the
// keyring. Every secret is tried, without an early exit.
func (c *Codec) Verify(purpose string, data, mac []byte) bool {
	valid := false
	for i := range c.keys {
		if hmac.Equal(purposeMAC(c.keys[i].mac, purpose, data), mac) {
			valid = true
		}
	}
	return valid
}

func purposeMAC(macKey []byte, purpose string, data []byte) []byte {
	h := hmac.New(sha256.New, macKey)
	h.Write([]byte(purpose))
	h.Write([]byte{0})
	h.Write(data)
	return h.Sum(nil)
}

func streamCode(s model.Stream) (byte, bool) {
	switch s {
	case model.StreamTransactional:
		return streamTransactional, true
	case model.StreamMarketing:
		return streamMarketing, true
	default:
		return 0, false
	}
}

func additionalData() []byte { return append([]byte{version}, label...) }

// Encode returns the token of t. Errors: model.ErrInvalid for a malformed
// organization or message ID, a recipient position outside [0,
// MaxRecipients) or a stream that is not transactional or marketing.
func (c *Codec) Encode(token Token) (string, error) {
	org, err := token.OrgID.UUID()
	if err != nil {
		return "", err //nolint:wrapcheck // already a model validation error
	}
	msg, err := token.MessageID.UUID()
	if err != nil {
		return "", err //nolint:wrapcheck // already a model validation error
	}
	if token.Recipient < 0 || token.Recipient >= MaxRecipients {
		return "", model.Invalid("recipient", "position out of range")
	}
	sc, ok := streamCode(token.Stream)
	if !ok {
		return "", model.Invalid("stream", "must be transactional or marketing")
	}
	payload := make([]byte, 0, payloadBytes)
	payload = append(payload, org[:]...)
	payload = append(payload, msg[:]...)
	payload = append(payload, byte(token.Recipient), sc)

	k := c.keys[0]
	h := hmac.New(sha256.New, k.iv)
	h.Write([]byte{version})
	h.Write(payload)
	iv := h.Sum(nil)[:ivBytes]

	raw := make([]byte, 0, rawBytes)
	raw = append(raw, version)
	raw = append(raw, iv...)
	raw = k.aead.Seal(raw, iv, payload, additionalData())
	return encoding.EncodeToString(raw), nil
}

// Decode opens a token and returns what it names. Every secret of the
// keyring is tried, without an early exit, and GCM compares the tag in
// constant time, so the time taken does not depend on which secret (if any)
// sealed it. Errors: ErrInvalid.
func (c *Codec) Decode(s string) (Token, error) {
	if len(s) != TokenLen {
		return Token{}, ErrInvalid
	}
	raw, err := encoding.DecodeString(s)
	if err != nil || len(raw) != rawBytes || raw[0] != version {
		return Token{}, ErrInvalid
	}
	iv, sealed := raw[1:1+ivBytes], raw[1+ivBytes:]
	ad := additionalData()
	var payload []byte
	for _, k := range c.keys {
		p, err := k.aead.Open(nil, iv, sealed, ad)
		if err == nil && payload == nil {
			payload = p
		}
	}
	if len(payload) != payloadBytes {
		return Token{}, ErrInvalid
	}
	var stream model.Stream
	switch payload[33] {
	case streamTransactional:
		stream = model.StreamTransactional
	case streamMarketing:
		stream = model.StreamMarketing
	default:
		return Token{}, ErrInvalid
	}
	var org, msg model.UUID
	copy(org[:], payload[:16])
	copy(msg[:], payload[16:32])
	return Token{
		OrgID: model.NewOrgID(org), MessageID: model.NewMessageID(msg), Recipient: int(payload[32]), Stream: stream,
	}, nil
}
