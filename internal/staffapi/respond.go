package staffapi

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/staff"
)

const (
	problemContentType = "application/problem+json"
	problemTypeBase    = "https://docs.concord.example/errors/"
	requestIDHeader    = "X-Request-Id"
)

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func newRequestID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "req_unavailable"
	}
	return "req_" + hex.EncodeToString(b[:])
}

// problem is an RFC 9457 problem document.
type problem struct {
	Type      string `json:"type"`
	Title     string `json:"title"`
	Status    int    `json:"status"`
	Reason    string `json:"reason"`
	Detail    string `json:"detail,omitempty"`
	Field     string `json:"field,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

func writeProblem(w http.ResponseWriter, status int, code reason.Reason, detail, field, requestID string) {
	info := reason.MustInfo(code)
	if status == 0 {
		status = info.HTTPStatus
	}
	if detail == "" {
		detail = info.Fix
	}
	words := strings.ToLower(strings.ReplaceAll(string(info.Reason), "_", " "))
	title := strings.ToUpper(words[:1]) + words[1:]
	body, err := json.Marshal(problem{
		Type: problemTypeBase + strings.ToLower(strings.ReplaceAll(string(info.Reason), "_", "-")), Title: title,
		Status: status, Reason: string(info.Reason), Detail: detail, Field: field, RequestID: requestID,
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if status == http.StatusServiceUnavailable || status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "5")
	}
	w.Header().Set("Content-Type", problemContentType)
	w.WriteHeader(status)
	writeBody(w, body)
}

// result classes of the requests metric: low cardinality, no identity.
const (
	resultOK              = "ok"
	resultInvalid         = "invalid"
	resultDenied          = "denied"
	resultUnauthenticated = "unauthenticated"
	resultNotStaff        = "not_staff"
	resultCSRF            = "csrf"
	resultCoreError       = "core_error"
)

// failure writes the problem for err and returns the result class.
func failure(w http.ResponseWriter, err error, requestID string) string {
	if invalidErr, ok := errors.AsType[*staff.InvalidError](err); ok {
		writeProblem(w, http.StatusBadRequest, reason.InvalidArgument, invalidErr.Message, invalidErr.Field, requestID)
		return resultInvalid
	}
	if errors.Is(err, staff.ErrDenied) {
		writeProblem(w, http.StatusForbidden, reason.UnauthorizedScope, "Your staff role does not allow this action.", "", requestID)
		return resultDenied
	}
	code, metadata, ok := reason.FromError(err)
	if !ok {
		code = reason.Internal
	}
	detail := ""
	if cerr, isConnect := errors.AsType[*connect.Error](err); isConnect && len(cerr.Details()) > 0 {
		detail = cerr.Message()
	}
	writeProblem(w, 0, code, detail, metadata["field"], requestID)
	return resultCoreError
}

var jsonMarshaler = protojson.MarshalOptions{UseProtoNames: true}

func writeProto(w http.ResponseWriter, status int, msg proto.Message) {
	body, err := jsonMarshaler.Marshal(msg)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, body); err != nil { // protojson adds random whitespace
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeBody(w, compact.Bytes())
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeBody(w, body)
}

func intParam(raw string) int {
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0
	}
	return n
}

// writeBody writes b; a failure means the client went away and the status
// line was already sent, so there is nothing left to report.
func writeBody(w http.ResponseWriter, b []byte) {
	if _, err := w.Write(b); err != nil {
		return
	}
}
