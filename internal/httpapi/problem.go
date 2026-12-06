package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/internal/platform/reason"
)

const problemContentType = "application/problem+json"

// problemTypeBase is the prefix of every problem "type" URI.
const problemTypeBase = "https://docs.concord.example/errors/"

// problem is an RFC 9457 problem document.
type problem struct {
	Type      string `json:"type"`
	Title     string `json:"title"`
	Status    int    `json:"status"`
	Reason    string `json:"reason"`
	Detail    string `json:"detail,omitempty"`
	Field     string `json:"field,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	// DNSProviderError classifies a DNS provider failure (auth_failed,
	// zone_not_found, ...); never provider text.
	DNSProviderError string `json:"dns_provider_error,omitempty"`
}

// Default Retry-After values (seconds) when the core gives no hint.
const (
	defaultRetryAfter429 = 60
	defaultRetryAfter503 = 5
)

func reasonTitle(r reason.Reason) string {
	s := strings.ToLower(strings.ReplaceAll(string(r), "_", " "))
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func reasonType(r reason.Reason) string {
	return problemTypeBase + strings.ToLower(strings.ReplaceAll(string(r), "_", "-"))
}

// writeProblem renders a problem document. status 0 uses the reason table.
// retryAfter (seconds) is only sent for 429 and 503; 0 selects a default.
func writeProblem(w http.ResponseWriter, r *http.Request, status int, rs reason.Reason, detail, field string, retryAfter int) {
	writeProblemDoc(w, r, status, rs, detail, field, retryAfter, "")
}

// writeProblemDoc is writeProblem with the DNS provider error code.
func writeProblemDoc(w http.ResponseWriter, r *http.Request, status int, rs reason.Reason, detail, field string, retryAfter int, dnsErr string) {
	info := reason.MustInfo(rs)
	if status == 0 {
		status = info.HTTPStatus
	}
	if detail == "" {
		detail = info.Fix
	}
	p := problem{
		Type: reasonType(info.Reason), Title: reasonTitle(info.Reason), Status: status,
		Reason: string(info.Reason), Detail: detail, Field: field, RequestID: requestIDFrom(r.Context()),
		DNSProviderError: dnsErr,
	}
	if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
		if retryAfter <= 0 {
			retryAfter = defaultRetryAfter429
			if status == http.StatusServiceUnavailable {
				retryAfter = defaultRetryAfter503
			}
		}
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(p); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", problemContentType)
	w.WriteHeader(status)
	writeBody(w, buf.Bytes())
}

// writeCoreError converts an error returned by the core client into a problem.
// Connect errors that carry no Concord ErrorInfo (transport failures, proxies)
// never expose their message: it can name internal hosts.
func writeCoreError(w http.ResponseWriter, r *http.Request, err error) {
	rs, md, ok := reason.FromError(err)
	if !ok {
		rs = reason.Internal
	}
	detail := ""
	var cerr *connect.Error
	if errors.As(err, &cerr) && len(cerr.Details()) > 0 {
		detail = cerr.Message()
	}
	retry := 0
	if v, found := md["retry_after"]; found {
		if n, perr := strconv.Atoi(v); perr == nil && n > 0 {
			retry = n
		}
	}
	dnsErr := md["dns_provider_error"]
	if !dnsErrorRE.MatchString(dnsErr) {
		dnsErr = ""
	}
	writeProblemDoc(w, r, 0, rs, detail, md["field"], retry, dnsErr)
}

// dnsErrorRE bounds the DNS provider error code copied into a problem.
var dnsErrorRE = regexp.MustCompile(`^[a-z_]{1,32}$`)

// invalid writes a 400 INVALID_ARGUMENT problem naming field.
func invalid(w http.ResponseWriter, r *http.Request, field, detail string) {
	writeProblem(w, r, 0, reason.InvalidArgument, detail, field, 0)
}
