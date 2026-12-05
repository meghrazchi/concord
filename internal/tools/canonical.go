package tools

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
)

// ArgsSHA256 returns the lower-case hex SHA-256 of the canonical JSON form of
// args: object keys sorted, insignificant whitespace removed, numbers kept as
// written, no HTML escaping. Inputs that are not valid JSON are hashed as
// raw bytes. The audit log stores this hash, never the arguments.
func ArgsSHA256(args json.RawMessage) string {
	sum := sha256.Sum256(Canonical(args))
	return hex.EncodeToString(sum[:])
}

// Canonical returns the canonical JSON form of raw (see ArgsSHA256), or raw
// itself when it is not a single JSON value. Empty input is "{}".
func Canonical(raw json.RawMessage) []byte {
	if len(bytes.TrimSpace(raw)) == 0 {
		return []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return raw
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return raw
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// RequestIDHeader is the correlation header echoed on every response.
const RequestIDHeader = "X-Request-Id"

const maxRequestIDLen = 128

// RequestID returns the request's X-Request-Id when it is 1-128 characters of
// [A-Za-z0-9._-], and a new random ID otherwise.
func RequestID(h http.Header) string {
	if id := h.Get(RequestIDHeader); validRequestID(id) {
		return id
	}
	return NewRequestID()
}

// NewRequestID returns "req_" followed by 32 random hex characters.
func NewRequestID() string { return "req_" + randomHex(16) }

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never fails (Go 1.24+).
	return hex.EncodeToString(b)
}

func validRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDLen {
		return false
	}
	for i := range len(id) {
		c := id[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}
