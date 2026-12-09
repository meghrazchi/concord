package feedback

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"strings"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Report address tokens (docs/DNS.md "Report addresses"). Every sending
// domain's DNS plan names its own report addresses,
// dmarc+<token>@<report host> and tlsrpt+<token>@<report host>, where the
// token is a truncated HMAC-SHA256 of the domain ID under a platform
// secret (CONCORD_REPORT_TOKEN_SECRETS). Nothing is stored: the core
// recomputes the token of the domain a report claims to be about and
// compares. A report whose token is not that domain's is dropped, so a
// report cannot be filed under a domain by naming it, and addresses cannot
// be made up without the secret.
//
// The token is published in DNS and is not a secret itself: anyone may
// send a report to a published address, exactly as anyone may send one to
// any DMARC rua. What the token guarantees is the mapping (the domain, and
// through it the organization), never the truth of the report's content.

const (
	// MinSecretBytes is the minimum length of a token secret.
	MinSecretBytes = 32
	// tokenBytes is the truncated MAC length: 120 bits, 24 base32
	// characters.
	tokenBytes = 15
	// TokenLength is the length of an encoded token.
	TokenLength = 24
	// tokenLabel separates this MAC from any other use of the secret.
	tokenLabel = "concord/report-address/v1\x00"
	// maxRecipientBytes bounds a recipient address (RFC 5321 path limit).
	maxRecipientBytes = 254
)

// Local-part prefixes of the report addresses.
const (
	DMARCPrefix  = "dmarc+"
	TLSRPTPrefix = "tlsrpt+"
)

var tokenEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// Tokens derives and verifies report address tokens. The first secret
// derives; every secret verifies, so a secret is rotated by putting the new
// one first, republishing the DNS plans, and removing the old one once
// every domain publishes the new address (reporters re-read the DMARC
// record for every report).
type Tokens struct {
	secrets [][]byte
}

// ErrNoSecrets is returned by NewTokens without secrets.
var ErrNoSecrets = errors.New("feedback: at least one report token secret is required")

// NewTokens returns the token codec. Every secret must be at least
// MinSecretBytes long.
func NewTokens(secrets ...[]byte) (*Tokens, error) {
	if len(secrets) == 0 {
		return nil, ErrNoSecrets
	}
	out := make([][]byte, 0, len(secrets))
	for _, s := range secrets {
		if len(s) < MinSecretBytes {
			return nil, errors.New("feedback: every report token secret must be at least 32 bytes")
		}
		out = append(out, append([]byte(nil), s...))
	}
	return &Tokens{secrets: out}, nil
}

// ParseSecrets parses comma-separated secrets (CONCORD_REPORT_TOKEN_SECRETS).
func ParseSecrets(s string) (*Tokens, error) {
	var secrets [][]byte
	for part := range strings.SplitSeq(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			secrets = append(secrets, []byte(p))
		}
	}
	return NewTokens(secrets...)
}

func mac(secret []byte, id model.DomainID) []byte {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte(tokenLabel))
	h.Write([]byte(id))
	return h.Sum(nil)[:tokenBytes]
}

// Token returns the current token of the domain id (lower-case base32).
func (t *Tokens) Token(id model.DomainID) string {
	return strings.ToLower(tokenEncoding.EncodeToString(mac(t.secrets[0], id)))
}

// Verify reports whether token is the domain's token under any secret, in
// constant time per secret. Case is ignored (mail systems may fold the
// local part).
func (t *Tokens) Verify(id model.DomainID, token string) bool {
	if len(token) != TokenLength {
		return false
	}
	got, err := tokenEncoding.DecodeString(strings.ToUpper(token))
	if err != nil || len(got) != tokenBytes {
		return false
	}
	ok := false
	for _, s := range t.secrets {
		if hmac.Equal(got, mac(s, id)) {
			ok = true
		}
	}
	return ok
}

// Address returns the report address of a domain for mailbox (for
// example "dmarc@dmarc.concord.example" becomes
// "dmarc+<token>@dmarc.concord.example"). A mailbox without "@" is
// returned unchanged.
func (t *Tokens) Address(mailbox string, id model.DomainID) string {
	local, host, ok := strings.Cut(mailbox, "@")
	if !ok {
		return mailbox
	}
	if base, _, found := strings.Cut(local, "+"); found {
		local = base
	}
	return local + "+" + t.Token(id) + "@" + host
}

// Recipient is a parsed report address.
type Recipient struct {
	// Kind is the report format the address takes.
	Kind model.ReportKind
	// Token is the address token (not yet verified).
	Token string
}

// ParseRecipient parses a report address: dmarc+<token>@host or
// tlsrpt+<token>@host (the local part case-insensitive). Errors:
// model.ErrInvalid for any other address.
func ParseRecipient(addr string) (Recipient, error) {
	if addr == "" || len(addr) > maxRecipientBytes {
		return Recipient{}, model.Invalid("recipient", "must be a report address of at most 254 bytes")
	}
	local, host, ok := strings.Cut(addr, "@")
	if !ok || host == "" || strings.ContainsAny(addr, " \t\r\n\x00<>\"") || strings.Contains(host, "@") {
		return Recipient{}, model.Invalid("recipient", "must be a report address like dmarc+<token>@host")
	}
	local = strings.ToLower(local)
	var recipient Recipient
	switch {
	case strings.HasPrefix(local, DMARCPrefix):
		recipient = Recipient{Kind: model.ReportDMARC, Token: strings.TrimPrefix(local, DMARCPrefix)}
	case strings.HasPrefix(local, TLSRPTPrefix):
		recipient = Recipient{Kind: model.ReportTLSRPT, Token: strings.TrimPrefix(local, TLSRPTPrefix)}
	default:
		return Recipient{}, model.Invalid("recipient", "must start with dmarc+ or tlsrpt+")
	}
	if len(recipient.Token) != TokenLength {
		return Recipient{}, model.Invalid("recipient", "has a malformed token")
	}
	return recipient, nil
}
