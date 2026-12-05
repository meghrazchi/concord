package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/meghrazchi/concord/internal/platform/reason"
)

// decodeJSON reads one strict JSON object from the (already size-limited)
// body into dst. It writes the problem itself and returns false on failure.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var mbe *http.MaxBytesError
		switch {
		case errors.As(err, &mbe):
			writeProblem(w, r, 0, reason.MessageTooLarge, tooLargeDetail(mbe.Limit), "", 0)
		case errors.Is(err, io.EOF):
			invalid(w, r, "", "The request body must be a JSON object.")
		default:
			invalid(w, r, "", "The request body is not valid JSON for this endpoint: "+jsonErrorHint(err))
		}
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeProblem(w, r, 0, reason.MessageTooLarge, tooLargeDetail(mbe.Limit), "", 0)
			return false
		}
		invalid(w, r, "", "The request body must contain exactly one JSON object.")
		return false
	}
	return true
}

func tooLargeDetail(limit int64) string {
	return "The request body exceeds the " + strconv.FormatInt(limit, 10) + " byte limit."
}

// jsonErrorHint describes a decode error without echoing request content.
func jsonErrorHint(err error) string {
	var ute *json.UnmarshalTypeError
	if errors.As(err, &ute) {
		if ute.Field != "" {
			return "field " + ute.Field + " has the wrong type"
		}
		return "a value has the wrong type"
	}
	if strings.HasPrefix(err.Error(), "json: unknown field") {
		// The name is client-supplied but is a field name, not message content.
		return strings.TrimPrefix(err.Error(), "json: ")
	}
	return "malformed JSON"
}

const (
	defaultPageLimit = 50
	maxPageLimit     = 100
	maxCursorLen     = 1024
	maxIdempotency   = 255
	maxIDLen         = 128
	maxEmailLen      = 320
)

// pageParams parses limit and cursor. ok is false after a problem was written.
func pageParams(w http.ResponseWriter, r *http.Request) (limit int32, cursor string, ok bool) {
	q := r.URL.Query()
	limit = defaultPageLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxPageLimit {
			invalid(w, r, "limit", "limit must be an integer between 1 and 100.")
			return 0, "", false
		}
		limit = int32(n) //nolint:gosec // G115: bounded to 1..100 above
	}
	cursor = q.Get("cursor")
	if len(cursor) > maxCursorLen {
		invalid(w, r, "cursor", "cursor is too long.")
		return 0, "", false
	}
	return limit, cursor, true
}

// idempotencyKey returns the Idempotency-Key header. When required is true a
// missing or malformed key writes a 400 and returns ok=false; otherwise a
// malformed key is rejected and a missing one yields "".
func idempotencyKey(w http.ResponseWriter, r *http.Request, required bool) (key string, ok bool) {
	vals := r.Header.Values("Idempotency-Key")
	if len(vals) == 0 || strings.TrimSpace(vals[0]) == "" {
		if required {
			invalid(w, r, "Idempotency-Key", "The Idempotency-Key header is required on this endpoint.")
			return "", false
		}
		return "", true
	}
	k := vals[0]
	if len(vals) > 1 || len(k) > maxIdempotency || !printableASCII(k) {
		invalid(w, r, "Idempotency-Key", "Idempotency-Key must be one printable ASCII value of at most 255 characters.")
		return "", false
	}
	return k, true
}

func printableASCII(s string) bool {
	for i := range len(s) {
		if c := s[i]; c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

// pathID validates an identifier path parameter.
func pathID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if id == "" || len(id) > maxIDLen || !printableASCII(id) {
		invalid(w, r, "id", "id is not a valid identifier.")
		return "", false
	}
	return id, true
}

// writeJSON renders v as the response body.
func writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		writeProblem(w, r, 0, reason.Internal, "", "", 0)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeBody(w, append(b, '\n'))
}

// writeBody writes b; a failure means the client went away and the status
// line was already sent, so there is nothing left to report.
func writeBody(w http.ResponseWriter, b []byte) {
	if _, err := w.Write(b); err != nil {
		return
	}
}
