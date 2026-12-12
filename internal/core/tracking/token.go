// Package tracking is opt-in click and open tracking in the Mail Core
// (docs/DELIVERABILITY.md, "Click and open tracking"): the signed tokens of
// the tracking URLs, the rewriter that puts them into the HTML of a message
// at delivery time, the classification of a request as a person or a
// machine, and the use cases behind the edge role's GET /c/{token} and
// GET /o/{token}.
//
// A token is sealed and authenticated with AES-256-GCM, like the
// unsubscribe token it is modeled on, so it is unforgeable and reveals
// neither the tenant, the message nor the destination:
//
//	token = base64url(version[1] || iv[12] || AES-256-GCM(enc, iv, payload, ad))
//	payload = kind[1] || org uuid[16] || message uuid[16] || recipient[1] ||
//	          link[2] || expires unix seconds[4] || url length[2] || url
//
// A click token carries the destination URL inside the sealed payload, so
// the redirect can only ever go to a URL the core itself put into the
// message: there is no url parameter to tamper with and no open redirect. An
// open token carries no URL. The IV is synthetic (HMAC-SHA256 over the
// payload), so a token is deterministic for its payload and no IV is reused
// with a different one. The keyring (CONCORD_TRACKING_SECRETS) rotates like
// CONCORD_UNSUBSCRIBE_SECRETS: the first secret seals and every secret opens.
package tracking

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Limits of a token.
const (
	// MinSecretBytes is the minimum length of a secret.
	MinSecretBytes = 32
	// MaxRecipients is the number of recipient positions a token can name.
	MaxRecipients = 256
	// MaxURLBytes is the longest destination a token carries. A longer link
	// is left as it is in the message, so a token stays below
	// MaxTokenBytes and the URL below the limits of mail clients.
	MaxURLBytes = 512
	// MaxLinks is the most links of one message that are rewritten.
	MaxLinks = 1 << 10
	// MaxTokenBytes bounds a token accepted from a request; every valid
	// token is shorter.
	MaxTokenBytes = 1024
)

const (
	version     byte = 1
	ivBytes          = 12
	tagBytes         = 16
	fixedBytes       = 1 + 16 + 16 + 1 + 2 + 4 + 2
	label            = "concord-tracking-v1"
	minRawBytes      = 1 + ivBytes + fixedBytes + tagBytes
)

// Kind says what a token tracks.
type Kind byte

// Token kinds.
const (
	// KindClick is the token of a rewritten link.
	KindClick Kind = 1
	// KindOpen is the token of the open pixel.
	KindOpen Kind = 2
)

var encoding = base64.RawURLEncoding.Strict()

// ErrInvalid reports a token that is not valid for this keyring (malformed,
// truncated, tampered with, or sealed by a secret that is no longer in the
// keyring). It matches model.ErrInvalid.
var ErrInvalid = fmt.Errorf("tracking: invalid token: %w", model.ErrInvalid)

// Token is what a tracking token names.
type Token struct {
	// Kind is click or open.
	Kind Kind
	// OrgID is the organization that sent the message.
	OrgID model.OrgID
	// MessageID is the message.
	MessageID model.MessageID
	// Recipient is the recipient's position in model.Message.Recipients.
	Recipient int
	// Link is the position of the link among the message's rewritten links
	// (zero for an open).
	Link int
	// ExpiresAt is when the token stops working (second precision).
	ExpiresAt time.Time
	// URL is the destination of a click: an absolute http or https URL of at
	// most MaxURLBytes. Empty for an open.
	URL string
}

// Expired reports whether the token no longer works at now.
func (t Token) Expired(now time.Time) bool { return !now.Before(t.ExpiresAt) }

type key struct {
	aead cipher.AEAD
	iv   []byte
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
		return nil, model.Invalid("tracking_secrets", "at least one secret is required")
	}
	codec := &Codec{keys: make([]key, 0, len(secrets))}
	for _, secret := range secrets {
		if len(secret) < MinSecretBytes {
			return nil, model.Invalid("tracking_secrets", "every secret must be at least 32 bytes")
		}
		block, err := aes.NewCipher(derive(secret, "enc"))
		if err != nil {
			return nil, fmt.Errorf("tracking: cipher: %w", err)
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, fmt.Errorf("tracking: gcm: %w", err)
		}
		codec.keys = append(codec.keys, key{aead: aead, iv: derive(secret, "iv")})
	}
	return codec, nil
}

// ParseSecrets splits a comma-separated keyring (CONCORD_TRACKING_SECRETS)
// and returns a codec over it.
func ParseSecrets(s string) (*Codec, error) {
	var secrets [][]byte
	for part := range strings.SplitSeq(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			secrets = append(secrets, []byte(p))
		}
	}
	return New(secrets...)
}

func additionalData() []byte { return append([]byte{version}, label...) }

// TrackableURL reports whether rawURL may be carried by a click token: an
// absolute http or https URL with a host, no credentials, at most
// MaxURLBytes, and only printable ASCII (no space, control character or
// non-ASCII byte, which mail clients and the Location header mangle).
func TrackableURL(rawURL string) bool {
	if rawURL == "" || len(rawURL) > MaxURLBytes {
		return false
	}
	for i := range len(rawURL) {
		if c := rawURL[i]; c <= 0x20 || c >= 0x7f {
			return false
		}
	}
	rest, ok := strings.CutPrefix(rawURL, "https://")
	if !ok {
		rest, ok = strings.CutPrefix(rawURL, "http://")
	}
	if !ok {
		return false
	}
	authority, _, _ := strings.Cut(rest, "/")
	authority, _, _ = strings.Cut(authority, "?")
	authority, _, _ = strings.Cut(authority, "#")
	return authority != "" && !strings.Contains(authority, "@") && !strings.HasPrefix(authority, ":")
}

// Encode returns the token of t. Errors: model.ErrInvalid for a malformed ID,
// a recipient position outside [0, MaxRecipients), a link outside
// [0, MaxLinks), a zero or out-of-range expiry, an unknown kind, a click
// whose URL is not TrackableURL, or an open that carries a URL.
func (c *Codec) Encode(token Token) (string, error) {
	org, err := token.OrgID.UUID()
	if err != nil {
		return "", err //nolint:wrapcheck // already a model validation error
	}
	msg, err := token.MessageID.UUID()
	if err != nil {
		return "", err //nolint:wrapcheck // already a model validation error
	}
	switch {
	case token.Recipient < 0 || token.Recipient >= MaxRecipients:
		return "", model.Invalid("recipient", "position out of range")
	case token.Link < 0 || token.Link >= MaxLinks:
		return "", model.Invalid("link", "position out of range")
	case token.ExpiresAt.Unix() <= 0 || token.ExpiresAt.Unix() > int64(^uint32(0)):
		return "", model.Invalid("expires_at", "must be a time between 1970 and 2106")
	case token.Kind == KindClick && !TrackableURL(token.URL):
		return "", model.Invalid("url", "must be an absolute http(s) URL of printable ASCII, at most 512 bytes")
	case token.Kind == KindOpen && token.URL != "":
		return "", model.Invalid("url", "an open token carries no URL")
	case token.Kind != KindClick && token.Kind != KindOpen:
		return "", model.Invalid("kind", "must be click or open")
	}
	payload := make([]byte, 0, fixedBytes+len(token.URL))
	payload = append(payload, byte(token.Kind))
	payload = append(payload, org[:]...)
	payload = append(payload, msg[:]...)
	payload = append(payload, byte(token.Recipient))
	payload = binary.BigEndian.AppendUint16(payload, uint16(token.Link))
	payload = binary.BigEndian.AppendUint32(payload, uint32(token.ExpiresAt.Unix())) //nolint:gosec // G115: range checked above
	payload = binary.BigEndian.AppendUint16(payload, uint16(len(token.URL)))         //nolint:gosec // G115: at most MaxURLBytes
	payload = append(payload, token.URL...)

	k := c.keys[0]
	h := hmac.New(sha256.New, k.iv)
	h.Write([]byte{version})
	h.Write(payload)
	iv := h.Sum(nil)[:ivBytes]

	raw := make([]byte, 0, 1+ivBytes+len(payload)+tagBytes)
	raw = append(raw, version)
	raw = append(raw, iv...)
	raw = k.aead.Seal(raw, iv, payload, additionalData())
	return encoding.EncodeToString(raw), nil
}

// Decode opens a token and returns what it names; it does not check the
// expiry (Token.Expired). Every secret of the keyring is tried, without an
// early exit, and GCM compares the tag in constant time, so the time taken
// does not depend on which secret (if any) sealed it. Errors: ErrInvalid.
func (c *Codec) Decode(s string) (Token, error) {
	if len(s) > MaxTokenBytes {
		return Token{}, ErrInvalid
	}
	raw, err := encoding.DecodeString(s)
	if err != nil || len(raw) < minRawBytes || raw[0] != version {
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
	return parsePayload(payload)
}

func parsePayload(payload []byte) (Token, error) {
	if len(payload) < fixedBytes {
		return Token{}, ErrInvalid
	}
	kind := Kind(payload[0])
	urlLen := int(binary.BigEndian.Uint16(payload[fixedBytes-2:]))
	url := string(payload[fixedBytes:])
	switch {
	case urlLen != len(url):
		return Token{}, ErrInvalid
	case kind == KindClick && !TrackableURL(url), kind == KindOpen && url != "", kind != KindClick && kind != KindOpen:
		return Token{}, ErrInvalid
	}
	var org, msg model.UUID
	copy(org[:], payload[1:17])
	copy(msg[:], payload[17:33])
	return Token{
		Kind: kind, OrgID: model.NewOrgID(org), MessageID: model.NewMessageID(msg), Recipient: int(payload[33]),
		Link:      int(binary.BigEndian.Uint16(payload[34:36])),
		ExpiresAt: time.Unix(int64(binary.BigEndian.Uint32(payload[36:40])), 0).UTC(), URL: url,
	}, nil
}
