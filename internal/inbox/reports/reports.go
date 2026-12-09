// Package reports forwards DMARC aggregate and TLS-RPT reports that arrive
// at the platform's report addresses to the core's FeedbackIngestService.
package reports

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/mimeparse"
)

// MaxBytes is the largest report the core accepts.
const MaxBytes = 10 << 20

// Kinds of report address.
const (
	KindDMARC  = "dmarc"
	KindTLSRPT = "tlsrpt"
)

// Outcomes of a forward (closed set, used as a metric label).
const (
	OutcomeStored    = "stored"
	OutcomeDuplicate = "duplicate"
	OutcomeDropped   = "dropped"
	OutcomeInvalid   = "invalid"
	OutcomeNoReport  = "no_report"
	OutcomeRetry     = "retry"
)

// ErrRetry means the core could not take the report now: answer the SMTP
// client with a temporary failure.
var ErrRetry = errors.New("reports: core unavailable, retry")

// Ingester is the part of the FeedbackIngestService client the forwarder
// uses.
type Ingester interface {
	IngestReport(context.Context, *connect.Request[corev1.IngestReportRequest]) (*connect.Response[corev1.IngestReportResponse], error)
}

// Addresses recognizes report addresses: dmarc+<token>@ and tlsrpt+<token>@
// at one of the configured domains.
type Addresses struct {
	domains []string
}

// NewAddresses returns a matcher for the given report domains.
func NewAddresses(domains []string) Addresses {
	out := make([]string, 0, len(domains))
	for _, d := range domains {
		if d = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), "."); d != "" {
			out = append(out, d)
		}
	}
	return Addresses{domains: out}
}

// Kind returns the report kind of addr, or "" when it is not a report
// address.
func (a Addresses) Kind(addr string) string {
	at := strings.LastIndexByte(addr, '@')
	if at <= 0 || len(addr) > 254 {
		return ""
	}
	local, domain := strings.ToLower(addr[:at]), strings.ToLower(strings.TrimSuffix(addr[at+1:], "."))
	if !slices.Contains(a.domains, domain) {
		return ""
	}
	for _, k := range []string{KindDMARC, KindTLSRPT} {
		if tok, ok := strings.CutPrefix(local, k+"+"); ok && tok != "" {
			return k
		}
	}
	return ""
}

var reportTypes = []string{
	"application/gzip", "application/x-gzip", "application/zip", "application/x-zip-compressed",
	"application/xml", "text/xml", "application/json", "application/tlsrpt+gzip", "application/tlsrpt+json",
}

var reportExts = []string{".gz", ".gzip", ".zip", ".xml", ".json"}

// Extract returns the report carried by a message: the first attachment
// whose content type or file name is a report format, or else the text
// body when it looks like XML or JSON. It returns nil when there is none or
// it is larger than MaxBytes.
func Extract(message *mimeparse.Message) []byte {
	if message == nil {
		return nil
	}
	for _, attachment := range message.Attachments {
		ct := strings.ToLower(attachment.ContentType)
		if i := strings.IndexByte(ct, ';'); i >= 0 {
			ct = ct[:i]
		}
		ct = strings.TrimSpace(ct)
		ext := strings.ToLower(path.Ext(attachment.Filename))
		if !slices.Contains(reportTypes, ct) && !slices.Contains(reportExts, ext) {
			continue
		}
		if len(attachment.Data) == 0 || len(attachment.Data) > MaxBytes {
			return nil
		}
		return attachment.Data
	}
	body := strings.TrimSpace(message.Text)
	if body == "" || len(body) > MaxBytes {
		return nil
	}
	if strings.HasPrefix(body, "<") || strings.HasPrefix(body, "{") {
		return []byte(body)
	}
	return nil
}

// Forward sends the report in m to the core for recipient. It returns the
// outcome; err is ErrRetry when the SMTP client should retry later. A
// report the core refuses as malformed is dropped (OutcomeInvalid, nil
// error): retrying cannot fix it.
func Forward(ctx context.Context, c Ingester, recipient string, m *mimeparse.Message) (string, error) {
	data := Extract(m)
	if data == nil {
		return OutcomeNoReport, nil
	}
	resp, err := c.IngestReport(ctx, connect.NewRequest(&corev1.IngestReportRequest{Recipient: recipient, Data: data}))
	if err != nil {
		switch connect.CodeOf(err) {
		case connect.CodeInvalidArgument, connect.CodeFailedPrecondition:
			return OutcomeInvalid, nil
		default:
			return OutcomeRetry, ErrRetry
		}
	}
	switch resp.Msg.GetOutcome() {
	case corev1.IngestOutcome_INGEST_OUTCOME_STORED:
		return OutcomeStored, nil
	case corev1.IngestOutcome_INGEST_OUTCOME_DUPLICATE:
		return OutcomeDuplicate, nil
	default:
		return OutcomeDropped, nil
	}
}
