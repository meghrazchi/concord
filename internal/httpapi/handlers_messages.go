package httpapi

import (
	"net/http"
	"slices"
	"strings"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

const (
	maxRecipients = 50
	maxTags       = 20
	maxHeaders    = 50
	maxSubject    = 998
)

type sendRequest struct {
	From    string            `json:"from"`
	To      []string          `json:"to"`
	CC      []string          `json:"cc"`
	BCC     []string          `json:"bcc"`
	Subject string            `json:"subject"`
	Text    string            `json:"text"`
	HTML    string            `json:"html"`
	Headers map[string]string `json:"headers"`
	Tags    []string          `json:"tags"`
	// Tracking asks for click and open tracking (true; the domain must have
	// turned it on) or switches it off (false). A transactional message is
	// not tracked unless true.
	Tracking *bool `json:"tracking"`
	// TemplateSlug sends the published version of a template instead of
	// subject, text and html; Variables fill its placeholders.
	TemplateSlug string         `json:"template_slug"`
	Variables    map[string]any `json:"variables"`
}

type rejectedRecipient struct {
	Email  string `json:"email"`
	Reason string `json:"reason"`
}

type sendResponse struct {
	MessageID string              `json:"message_id"`
	Status    string              `json:"status"`
	Accepted  []string            `json:"accepted"`
	Rejected  []rejectedRecipient `json:"rejected"`
}

// validateSend returns the offending field and a message, or "" when valid.
func validateSend(in *sendRequest) (field, msg string) {
	switch n := len(in.To) + len(in.CC) + len(in.BCC); {
	case in.From == "":
		return "from", "from is required."
	case n == 0:
		return "to", "At least one recipient is required."
	case n > maxRecipients:
		return "to", "A send call accepts at most 50 recipients."
	case len(in.Subject) > maxSubject:
		return "subject", "subject is too long."
	case len(in.Tags) > maxTags:
		return "tags", "At most 20 tags are allowed."
	case len(in.Headers) > maxHeaders:
		return "headers", "At most 50 custom headers are allowed."
	}
	for n, v := range in.Headers {
		if !validHeaderName(n) {
			return "headers", "A custom header name is not a valid RFC 5322 field name or is reserved."
		}
		if strings.ContainsAny(v, "\r\n\x00") || len(v) > maxHeaderValue {
			return "headers", "A custom header value must be a single line of at most 998 characters."
		}
	}
	return "", ""
}

const maxHeaderValue = 998

// reservedHeaders are set by Concord and may not be supplied by callers.
var reservedHeaders = map[string]bool{
	"from": true, "to": true, "cc": true, "bcc": true, "subject": true, "date": true,
	"message-id": true, "return-path": true, "dkim-signature": true, "sender": true,
	"reply-to-envelope": true, "received": true, "mime-version": true, "content-type": true,
	"content-transfer-encoding": true,
}

// validHeaderName reports whether n is an RFC 5322 field name (printable
// ASCII without ':' or space) that callers are allowed to set.
func validHeaderName(n string) bool {
	if n == "" || len(n) > 78 || reservedHeaders[strings.ToLower(n)] {
		return false
	}
	for i := range len(n) {
		if c := n[i]; c < 0x21 || c > 0x7e || c == ':' {
			return false
		}
	}
	return true
}

func (a *API) sendTransactional(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	var in sendRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if field, msg := validateSend(&in); field != "" {
		invalid(w, r, field, msg)
		return
	}
	variables, ok := variablesStruct(w, r, in.Variables)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.SendMessageRequest{
		From: in.From, To: in.To, Cc: in.CC, Bcc: in.BCC, Subject: in.Subject,
		Text: in.Text, Html: in.HTML, Headers: sortedHeaders(in.Headers), Tags: in.Tags, Tracking: in.Tracking,
		TemplateSlug: in.TemplateSlug, Variables: variables,
		IdempotencyKey: key, Stream: corev1.Stream_STREAM_TRANSACTIONAL,
	}, a.messages.SendMessage)
	if !ok {
		return
	}
	out := sendResponse{MessageID: res.GetMessageId(), Status: "queued", Accepted: []string{}, Rejected: []rejectedRecipient{}}
	for _, rc := range res.GetRecipients() {
		switch rc.GetStatus() {
		case corev1.RecipientStatus_RECIPIENT_STATUS_REJECTED, corev1.RecipientStatus_RECIPIENT_STATUS_SUPPRESSED:
			why := rc.GetReason()
			if why == "" {
				why = enumName(rc.GetStatus().String(), "RECIPIENT_STATUS_")
			}
			out.Rejected = append(out.Rejected, rejectedRecipient{Email: rc.GetEmail(), Reason: why})
		default:
			out.Accepted = append(out.Accepted, rc.GetEmail())
		}
	}
	writeJSON(w, r, http.StatusAccepted, out)
}

type recipientJSON struct {
	Email        string  `json:"email"`
	Type         string  `json:"type"`
	Status       string  `json:"status"`
	LastSMTPCode *uint32 `json:"last_smtp_code"`
	LastEventAt  *string `json:"last_event_at"`
}

type messageJSON struct {
	ID         string          `json:"id"`
	From       string          `json:"from"`
	Stream     string          `json:"stream"`
	Tags       []string        `json:"tags"`
	SizeBytes  int64           `json:"size_bytes"`
	CreatedAt  *string         `json:"created_at"`
	Recipients []recipientJSON `json:"recipients"`
}

func (a *API) getMessage(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetMessageRequest{MessageId: id}, a.messages.GetMessage)
	if !ok {
		return
	}
	m := res.GetMessage()
	tags := m.GetTags()
	if tags == nil {
		tags = []string{}
	}
	writeJSON(w, r, http.StatusOK, messageJSON{
		ID: m.GetId(), From: m.GetFrom(), Stream: streamName(m.GetStream()), Tags: tags,
		SizeBytes: m.GetSizeBytes(), CreatedAt: rfc3339(m.GetCreateTime()),
		Recipients: mapSlice(m.GetRecipients(), func(rc *corev1.Recipient) recipientJSON {
			var code *uint32
			if c := rc.GetLastSmtpCode(); c != 0 {
				code = &c
			}
			return recipientJSON{
				Email: rc.GetEmail(), Type: enumName(rc.GetType().String(), "RECIPIENT_TYPE_"),
				Status:       enumName(rc.GetStatus().String(), "RECIPIENT_STATUS_"),
				LastSMTPCode: code, LastEventAt: rfc3339(rc.GetLastEventTime()),
			}
		}),
	})
}

type eventJSON struct {
	ID         string  `json:"id"`
	Type       string  `json:"type"`
	Recipient  string  `json:"recipient"`
	SMTPCode   *uint32 `json:"smtp_code"`
	Detail     string  `json:"detail"`
	OccurredAt *string `json:"occurred_at"`
}

func (a *API) listMessageEvents(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListMessageEventsRequest{
		MessageId: id, Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor},
	}, a.messages.ListMessageEvents)
	if !ok {
		return
	}
	data := mapSlice(res.GetEvents(), func(e *corev1.MessageEvent) eventJSON {
		var code *uint32
		if c := e.GetSmtpCode(); c != 0 {
			code = &c
		}
		return eventJSON{
			ID: e.GetId(), Type: enumName(e.GetType().String(), "EVENT_TYPE_"), Recipient: e.GetRecipient(),
			SMTPCode: code, Detail: e.GetDetail(), OccurredAt: rfc3339(e.GetOccurTime()),
		}
	})
	writeJSON(w, r, http.StatusOK, newPage(data, res.GetPage().GetNextPageToken()))
}

// validEmailParam validates an address-shaped value for path and query use.
func validEmailParam(s string) bool {
	if s == "" || len(s) > maxEmailLen || strings.Count(s, "@") != 1 {
		return false
	}
	for i := range len(s) {
		if c := s[i]; c <= ' ' || c == 0x7f {
			return false
		}
	}
	return !strings.HasPrefix(s, "@") && !strings.HasSuffix(s, "@")
}

type lintRequest struct {
	From    string            `json:"from"`
	To      []string          `json:"to"`
	CC      []string          `json:"cc"`
	Subject string            `json:"subject"`
	Text    string            `json:"text"`
	HTML    string            `json:"html"`
	Headers map[string]string `json:"headers"`
	Stream  string            `json:"stream"`
}

type lintFindingJSON struct {
	Rule    string  `json:"rule"`
	Weight  float64 `json:"weight"`
	Count   uint32  `json:"count"`
	Summary string  `json:"summary"`
	Fix     string  `json:"fix"`
}

type spamJSON struct {
	Verdict     string   `json:"verdict"`
	Score       float64  `json:"score"`
	WarnScore   float64  `json:"warn_score"`
	RejectScore float64  `json:"reject_score"`
	Symbols     []string `json:"symbols"`
}

type lintResultJSON struct {
	Score       float64           `json:"score"`
	Verdict     string            `json:"verdict"`
	WarnScore   float64           `json:"warn_score"`
	RejectScore float64           `json:"reject_score"`
	Findings    []lintFindingJSON `json:"findings"`
	Spam        *spamJSON         `json:"spam,omitempty"`
}

var lintStreams = map[string]corev1.Stream{
	"":              corev1.Stream_STREAM_TRANSACTIONAL,
	"transactional": corev1.Stream_STREAM_TRANSACTIONAL,
	"marketing":     corev1.Stream_STREAM_MARKETING,
}

// lintMessage serves POST /v1/messages/lint: the content verdict of a
// draft, without sending it.
func (a *API) lintMessage(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	var in lintRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	stream, ok := lintStreams[in.Stream]
	if !ok {
		invalid(w, r, "stream", "stream must be transactional or marketing.")
		return
	}
	// Recipients are optional on a draft; the core then uses a placeholder.
	check := sendRequest{From: in.From, To: in.To, CC: in.CC, Subject: in.Subject, Headers: in.Headers}
	if len(check.To)+len(check.CC) == 0 {
		check.To = []string{"recipient@example.com"}
	}
	if field, msg := validateSend(&check); field != "" {
		invalid(w, r, field, msg)
		return
	}
	res, ok := call(a, w, r, &corev1.LintMessageRequest{
		From: in.From, To: in.To, Cc: in.CC, Subject: in.Subject, Text: in.Text, Html: in.HTML,
		Headers: sortedHeaders(in.Headers), Stream: stream,
	}, a.messages.LintMessage)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toLintResult(res))
}

// toLintResult converts a content verdict to its REST form.
func toLintResult(res *corev1.LintMessageResponse) lintResultJSON {
	out := lintResultJSON{
		Score: res.GetScore(), Verdict: enumName(res.GetVerdict().String(), "CONTENT_VERDICT_"),
		WarnScore: res.GetWarnScore(), RejectScore: res.GetRejectScore(),
		Findings: mapSlice(res.GetFindings(), func(f *corev1.ContentFinding) lintFindingJSON {
			return lintFindingJSON{Rule: f.GetRule(), Weight: f.GetWeight(), Count: f.GetCount(), Summary: f.GetSummary(), Fix: f.GetFix()}
		}),
	}
	if s := res.GetSpam(); s != nil {
		syms := s.GetSymbols()
		if syms == nil {
			syms = []string{}
		}
		out.Spam = &spamJSON{
			Verdict: enumName(s.GetVerdict().String(), "CONTENT_VERDICT_"), Score: s.GetScore(),
			WarnScore: s.GetWarnScore(), RejectScore: s.GetRejectScore(), Symbols: syms,
		}
	}
	return out
}

// sortedHeaders converts a header map in name order.
func sortedHeaders(in map[string]string) []*corev1.Header {
	names := make([]string, 0, len(in))
	for n := range in {
		names = append(names, n)
	}
	slices.Sort(names)
	out := make([]*corev1.Header, 0, len(names))
	for _, n := range names {
		out = append(out, &corev1.Header{Name: n, Value: in[n]})
	}
	return out
}
