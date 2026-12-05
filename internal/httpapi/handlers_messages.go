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
	return "", ""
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
	names := make([]string, 0, len(in.Headers))
	for n := range in.Headers {
		names = append(names, n)
	}
	slices.Sort(names)
	hdrs := make([]*corev1.Header, 0, len(names))
	for _, n := range names {
		hdrs = append(hdrs, &corev1.Header{Name: n, Value: in.Headers[n]})
	}
	res, ok := call(a, w, r, &corev1.SendMessageRequest{
		From: in.From, To: in.To, Cc: in.CC, Bcc: in.BCC, Subject: in.Subject,
		Text: in.Text, Html: in.HTML, Headers: hdrs, Tags: in.Tags,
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
