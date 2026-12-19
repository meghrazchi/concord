package model

import (
	"net/mail"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// MaxEmailLen is the maximum length of an address (RFC 5321 §4.5.3.1.3 path
// limit minus the angle brackets).
const MaxEmailLen = 254

const maxLocalPartLen = 64

// idnaProfile converts domains to A-labels with the IDNA2008 lookup rules
// browsers and mail software use (UTS #46, transitional processing off).
var idnaProfile = idna.New(
	idna.MapForLookup(),
	idna.BidiRule(),
	idna.ValidateLabels(true),
	idna.VerifyDNSLength(true),
	idna.StrictDomainName(true),
	idna.Transitional(false),
)

// NormalizeDomain returns the lower-case A-label (punycode) form of name
// without a trailing dot. It rejects names that are not valid hostnames with
// at least two labels.
func NormalizeDomain(name string) (string, error) {
	name = strings.TrimSuffix(strings.TrimSpace(name), ".")
	if name == "" || !utf8.ValidString(name) {
		return "", Invalid("domain", "must be a domain name")
	}
	ascii, err := idnaProfile.ToASCII(name)
	if err != nil {
		return "", Invalid("domain", "not a valid internationalized domain name")
	}
	// The IDNA library refuses a trailing dot that mapping exposes (a soft
	// hyphen after the dot); the trim below keeps the output normalizing to
	// itself should a library version allow it.
	ascii = strings.TrimSuffix(strings.ToLower(ascii), ".")
	if !strings.Contains(ascii, ".") {
		return "", Invalid("domain", "must have at least two labels")
	}
	// Mapping can also empty an inner label (a soft hyphen is removed),
	// leaving "a..b": refuse it.
	if slices.Contains(strings.Split(ascii, "."), "") {
		return "", Invalid("domain", "must not have an empty label")
	}
	// ToASCII does not validate every label it encodes (combining marks can
	// yield an A-label that fails the label rules when decoded), so the
	// result must convert to itself: the output always normalizes to itself.
	if again, err := idnaProfile.ToASCII(ascii); err != nil || !strings.EqualFold(again, ascii) {
		return "", Invalid("domain", "not a valid internationalized domain name")
	}
	return ascii, nil
}

// NormalizeEmail parses a bare address (no display name, no angle brackets,
// no quoted local part, no address literal),
// converts the domain to lower-case A-label form and returns
// "local@domain". The local part keeps its case (RFC 5321 §2.4); stores
// compare addresses case-insensitively.
func NormalizeEmail(addr string) (string, error) {
	if addr == "" || len(addr) > 4*MaxEmailLen || strings.ContainsAny(addr, "<>\r\n\x00") {
		return "", Invalid("email", "must be a bare e-mail address")
	}
	parsed, err := mail.ParseAddress(addr)
	if err != nil || parsed.Name != "" || parsed.Address != addr {
		return "", Invalid("email", "must be a bare e-mail address")
	}
	at := strings.LastIndexByte(parsed.Address, '@')
	local, domain := parsed.Address[:at], parsed.Address[at+1:]
	if len(local) > maxLocalPartLen {
		return "", Invalid("email", "local part longer than 64 octets")
	}
	if strings.HasPrefix(domain, "[") {
		return "", Invalid("email", "address literals are not accepted")
	}
	d, err := NormalizeDomain(domain)
	if err != nil {
		return "", Invalid("email", "invalid domain")
	}
	out := local + "@" + d
	if len(out) > MaxEmailLen {
		return "", Invalid("email", "longer than 254 octets")
	}
	return out, nil
}

// ParseMailbox parses "Display Name <local@domain>" or a bare address and
// returns the display name and the normalized address.
func ParseMailbox(s string) (name, addr string, err error) {
	if s == "" || len(s) > 4*MaxEmailLen || strings.ContainsAny(s, "\r\n\x00") {
		return "", "", Invalid("address", "must be a mailbox")
	}
	parsed, perr := mail.ParseAddress(s)
	if perr != nil {
		return "", "", Invalid("address", "must be a mailbox")
	}
	addr, err = NormalizeEmail(parsed.Address)
	if err != nil {
		return "", "", err
	}
	return parsed.Name, addr, nil
}

// EmailDomain returns the domain part of a normalized address.
func EmailDomain(addr string) string {
	if at := strings.LastIndexByte(addr, '@'); at >= 0 {
		return addr[at+1:]
	}
	return ""
}

// ValidateHeaderValue rejects values that could inject headers or break
// framing: CR, LF and NUL anywhere, and values that are not valid UTF-8.
func ValidateHeaderValue(v string) error {
	if strings.ContainsAny(v, "\r\n\x00") {
		return Invalid("header", "must not contain CR, LF or NUL")
	}
	if !utf8.ValidString(v) {
		return Invalid("header", "must be valid UTF-8")
	}
	return nil
}

// ValidateHeaderName checks an RFC 5322 field name: 1-76 printable ASCII
// characters except colon and space.
func ValidateHeaderName(n string) error {
	if n == "" || len(n) > 76 {
		return Invalid("header", "name must be 1-76 characters")
	}
	for i := range len(n) {
		if c := n[i]; c < 0x21 || c > 0x7e || c == ':' {
			return Invalid("header", "name must be printable ASCII without colon")
		}
	}
	return nil
}
