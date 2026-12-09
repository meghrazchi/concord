// Package verp encodes and verifies VERP return paths (variable envelope
// return path). Every outbound recipient gets its own envelope sender whose
// local part names the organization, the message and the recipient's
// position in the message, authenticated with a truncated HMAC-SHA256, so a
// bounce or delivery report can be tied to its message without trusting any
// other field of the report, and a forged report cannot name another
// tenant's message.
//
// Layout of the local part (64 characters, the RFC 5321 limit):
//
//	"b" + base32(org uuid[16] || message uuid[16] || recipient index[1] || mac[6])
//
// base32 is the RFC 4648 alphabet in lower case without padding, so the
// token survives receivers that fold the case of local parts. mac is the
// first 6 bytes of HMAC-SHA256(secret, "concord-verp-v1" || payload).
// Secrets are a keyring: the first signs, every one verifies, so a secret can
// be rotated while bounces of mail sent under the old one still arrive.
package verp

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"fmt"
	"strings"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Prefix starts every VERP local part.
const Prefix = "b"

// MinSecretBytes is the minimum length of a secret.
const MinSecretBytes = 32

// MaxRecipients is the number of recipient positions a token can name.
const MaxRecipients = 256

const (
	macBytes     = 6
	payloadBytes = 16 + 16 + 1
	tokenBytes   = payloadBytes + macBytes
	// LocalPartLen is the length of an encoded local part.
	LocalPartLen = 1 + (tokenBytes*8+4)/5
)

const domainSeparator = "concord-verp-v1"

var encoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// ErrInvalid reports a return path that is not a valid token of this
// keyring (malformed, truncated, or a wrong MAC). It matches
// model.ErrInvalid.
var ErrInvalid = fmt.Errorf("verp: invalid return path: %w", model.ErrInvalid)

// Token is what a return path identifies.
type Token struct {
	// OrgID is the organization that sent the message.
	OrgID model.OrgID
	// MessageID is the message.
	MessageID model.MessageID
	// Recipient is the recipient's position in model.Message.Recipients.
	Recipient int
}

// Codec encodes and verifies tokens with a keyring.
type Codec struct {
	secrets [][]byte
}

// New returns a codec; secrets[0] signs new tokens and every secret
// verifies. Errors: model.ErrInvalid when there is no secret or one is
// shorter than MinSecretBytes.
func New(secrets ...[]byte) (*Codec, error) {
	if len(secrets) == 0 {
		return nil, model.Invalid("verp_secrets", "at least one secret is required")
	}
	c := &Codec{secrets: make([][]byte, 0, len(secrets))}
	for _, s := range secrets {
		if len(s) < MinSecretBytes {
			return nil, model.Invalid("verp_secrets", "every secret must be at least 32 bytes")
		}
		c.secrets = append(c.secrets, append([]byte(nil), s...))
	}
	return c, nil
}

// ParseSecrets splits a comma-separated keyring (CONCORD_VERP_SECRETS) and
// returns a codec over it.
func ParseSecrets(s string) (*Codec, error) {
	var secrets [][]byte
	for part := range strings.SplitSeq(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			secrets = append(secrets, []byte(p))
		}
	}
	return New(secrets...)
}

func mac(secret, payload []byte) []byte {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte(domainSeparator))
	h.Write(payload)
	return h.Sum(nil)[:macBytes]
}

// LocalPart returns the VERP local part of t. Errors: model.ErrInvalid for
// a malformed organization or message ID or a recipient position outside
// [0, MaxRecipients).
func (c *Codec) LocalPart(token Token) (string, error) {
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
	buf := make([]byte, 0, tokenBytes)
	buf = append(buf, org[:]...)
	buf = append(buf, msg[:]...)
	buf = append(buf, byte(token.Recipient))
	buf = append(buf, mac(c.secrets[0], buf)...)
	return Prefix + encoding.EncodeToString(buf), nil
}

// Address returns the VERP envelope sender of t at domain.
func (c *Codec) Address(t Token, domain string) (string, error) {
	local, err := c.LocalPart(t)
	if err != nil {
		return "", err
	}
	return local + "@" + domain, nil
}

// Decode verifies a VERP address or bare local part and returns its token.
// The comparison of the MAC is constant time. Errors: ErrInvalid.
func (c *Codec) Decode(addr string) (Token, error) {
	local := addr
	if at := strings.LastIndexByte(addr, '@'); at >= 0 {
		local = addr[:at]
	}
	if len(local) != LocalPartLen || !strings.HasPrefix(strings.ToLower(local), Prefix) {
		return Token{}, ErrInvalid
	}
	body := strings.ToLower(local[len(Prefix):])
	raw, err := encoding.DecodeString(body)
	// Re-encoding rejects non-zero trailing bits, so every token has exactly
	// one spelling (up to case).
	if err != nil || len(raw) != tokenBytes || encoding.EncodeToString(raw) != body {
		return Token{}, ErrInvalid
	}
	payload, got := raw[:payloadBytes], raw[payloadBytes:]
	ok := 0
	for _, s := range c.secrets { // every secret is tried: no early exit
		ok |= subtle.ConstantTimeCompare(mac(s, payload), got)
	}
	if ok == 0 {
		return Token{}, ErrInvalid
	}
	var org, msg model.UUID
	copy(org[:], payload[:16])
	copy(msg[:], payload[16:32])
	return Token{OrgID: model.NewOrgID(org), MessageID: model.NewMessageID(msg), Recipient: int(payload[32])}, nil
}
