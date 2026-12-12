package searchindex

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// maxMessageIDLen bounds a Message-ID header value (RFC 5322 line limit).
const maxMessageIDLen = 998

// MessageID is the ID a message is indexed under inside its mailbox. It is
// the same whether the message is seen by the MTA hook on delivery or read
// back from the mail server later (reindex), although the server adds
// headers in between:
//
//   - a message with a well-formed Message-ID header is identified by it
//     (NormalizeMessageID), so two different messages that share a
//     Message-ID in one mailbox are one document, as a mail client threading
//     by Message-ID would also treat them;
//   - any other message by a digest of its headers without the trace and
//     transport headers added in transit or by the store (see
//     ignoredHeader), and of its body, with line endings normalised.
//
// The ID is a hex digest with a prefix naming its kind, so it is always a
// valid document reference.
func MessageID(raw []byte) string {
	headers, body := splitMessage(raw)
	for _, header := range headers {
		if header.name == "message-id" {
			if normalized, ok := NormalizeMessageID(header.value); ok {
				return "m" + digest(normalized)
			}
			break // a malformed Message-ID is not an identity: fall back
		}
	}
	hash := sha256.New()
	for _, header := range headers {
		if ignoredHeader(header.name) {
			continue
		}
		hash.Write([]byte(header.name + ":" + header.value + "\n"))
	}
	hash.Write([]byte("\n"))
	hash.Write(body)
	return "h" + hex.EncodeToString(hash.Sum(nil)[:16])
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

// NormalizeMessageID returns the canonical form of a Message-ID header
// value: "<local@domain>" with the local part as written and the domain in
// lower case. ok is false when the value is not a single well-formed
// message identifier (empty, no angle brackets around one local@domain, white
// space or angle brackets inside, over 998 bytes). Normalising a normalised
// value returns it unchanged.
func NormalizeMessageID(value string) (normalized string, ok bool) {
	value = strings.TrimSpace(value)
	if len(value) > maxMessageIDLen || len(value) < len("<a@b>") || value[0] != '<' || value[len(value)-1] != '>' {
		return "", false
	}
	inner := value[1 : len(value)-1]
	at := strings.LastIndexByte(inner, '@')
	if at < 1 || at == len(inner)-1 {
		return "", false
	}
	for _, r := range inner {
		if r <= ' ' || r == 0x7f || r == '<' || r == '>' {
			return "", false
		}
	}
	return "<" + inner[:at] + "@" + lowerASCII(inner[at+1:]) + ">", true
}

// lowerASCII lower-cases the ASCII letters of s and keeps every other byte.
// strings.ToLower would replace each invalid UTF-8 byte with U+FFFD (three
// bytes), so a normalised value could outgrow maxMessageIDLen and fail its
// own normalisation; lowering ASCII alone keeps the length and makes the
// result idempotent. Domains are ASCII (IDNA A-labels) in practice.
func lowerASCII(s string) string {
	lowered := []byte(s)
	for i, b := range lowered {
		if 'A' <= b && b <= 'Z' {
			lowered[i] = b + ('a' - 'A')
		}
	}
	return string(lowered)
}

// ignoredHeader reports whether a header (lower-case name) is added in
// transit or by the mail store, so the same message carries different values
// of it at delivery and at rest.
func ignoredHeader(name string) bool {
	switch name {
	case "received", "return-path", "delivered-to", "x-original-to", "authentication-results", "dkim-signature":
		return true
	}
	for _, prefix := range []string{"arc-", "x-spam-", "x-stalwart-", "x-concord-"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

type header struct {
	// name is lower case; value is unfolded and trimmed.
	name, value string
}

// splitMessage splits a message into its headers and its body, with line
// endings normalised to LF. It never fails: bytes that are not a header
// block end the headers.
func splitMessage(raw []byte) ([]header, []byte) {
	text := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
	block, body, _ := strings.Cut(text, "\n\n")
	var headers []header
	for _, line := range strings.Split(block, "\n") {
		if line == "" {
			continue
		}
		if (line[0] == ' ' || line[0] == '\t') && len(headers) > 0 {
			last := &headers[len(headers)-1]
			last.value = strings.TrimSpace(last.value + " " + strings.TrimSpace(line))
			continue
		}
		name, value, found := strings.Cut(line, ":")
		if !found {
			headers = append(headers, header{value: line}) // not a header: still part of the identity
			continue
		}
		headers = append(headers, header{name: strings.ToLower(strings.TrimSpace(name)), value: strings.TrimSpace(value)})
	}
	return headers, []byte(body)
}
