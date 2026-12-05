// Package transport declares the outbound mail transport used by the
// delivery pipeline: it hands one signed message to the next hop and reports
// a result per recipient. Drivers live in sub-packages (transport/smtp).
package transport

import (
	"context"
	"strings"
)

// Outcome is the per-recipient result of one delivery attempt.
type Outcome string

// Outcomes. A 2xx reply means the next hop accepted the message (sent), a 4xx
// reply is temporary (deferred, retry later) and a 5xx reply is permanent
// (bounced).
const (
	OutcomeSent     Outcome = "sent"
	OutcomeDeferred Outcome = "deferred"
	OutcomeBounced  Outcome = "bounced"
)

// OutcomeForCode classifies an SMTP reply code.
func OutcomeForCode(code int) Outcome {
	switch {
	case code >= 200 && code < 300:
		return OutcomeSent
	case code >= 500 && code < 600:
		return OutcomeBounced
	default:
		return OutcomeDeferred
	}
}

// Envelope is the SMTP envelope of one delivery attempt.
type Envelope struct {
	// From is the envelope sender (MAIL FROM).
	From string
	// To are the envelope recipients (RCPT TO), in order.
	To []string
}

// Result is the outcome for one envelope recipient.
type Result struct {
	// Recipient is the envelope recipient.
	Recipient string
	// Outcome is the classification of Code.
	Outcome Outcome
	// Code is the SMTP reply code (0 when no reply was received).
	Code int
	// Enhanced is the RFC 3463 enhanced status code, for example "5.1.1"
	// (empty when the server sent none).
	Enhanced string
	// Detail is a short, sanitized diagnostic from the server reply.
	Detail string
}

// HardBounce reports whether the result is a permanent failure of the
// mailbox itself (enhanced status 5.1.x: bad address or domain), as opposed
// to a policy or content refusal.
func (r Result) HardBounce() bool {
	return r.Outcome == OutcomeBounced && strings.HasPrefix(r.Enhanced, "5.1.")
}

// Transport delivers messages to the next hop.
type Transport interface {
	// Send delivers msg (CRLF line endings, signed) to env.To and returns one
	// Result per recipient in envelope order. An error means no recipient
	// was attempted (connection, TLS or authentication failure, or a
	// rejected MAIL FROM without a reply code); the caller retries later.
	Send(ctx context.Context, env Envelope, msg []byte) ([]Result, error)
}

// maxDetail bounds Result.Detail.
const maxDetail = 200

// SanitizeDetail makes a server reply safe to store: printable ASCII only,
// whitespace collapsed, at most 200 bytes.
func SanitizeDetail(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		switch {
		case r == ' ' || r == '\t' || r == '\r' || r == '\n':
			space = b.Len() > 0
			continue
		case r < 0x21 || r > 0x7e:
			r = '?'
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		if b.Len() >= maxDetail {
			break
		}
		b.WriteRune(r)
	}
	out := b.String()
	if len(out) > maxDetail {
		out = out[:maxDetail]
	}
	return out
}
