// Package transport declares the outbound mail transport used by the
// delivery pipeline: it hands one signed message to the next hop and reports
// a result per recipient. Drivers live in sub-packages (transport/smtp).
package transport

import (
	"context"
	"strings"

	"github.com/meghrazchi/concord/internal/core/model"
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

	// The fields below describe the message for drivers that track
	// recipients after the hand-off (VERP return paths, traffic shaping).
	// The SMTP relay ignores them.

	// OrgID is the sending organization.
	OrgID model.OrgID
	// MessageID is the message.
	MessageID model.MessageID
	// Stream is the message's traffic stream.
	Stream model.Stream
	// Tier is the organization's trust tier; empty when unknown.
	Tier model.TrustTier
	// Positions holds, for each To[i], the recipient's index in
	// model.Message.Recipients; nil when unknown.
	Positions []int
	// Domain is the verified sending domain the message is signed for. The
	// From address may be on a subdomain of it, but the return-path host
	// customers publish is bounce.<Domain>.
	Domain string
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
func SanitizeDetail(reply string) string {
	var detail strings.Builder
	isPendingSpace := false
	for _, char := range reply {
		switch {
		case char == ' ' || char == '\t' || char == '\r' || char == '\n':
			isPendingSpace = detail.Len() > 0
			continue
		case char < 0x21 || char > 0x7e:
			char = '?'
		}
		if isPendingSpace {
			detail.WriteByte(' ')
			isPendingSpace = false
		}
		if detail.Len() >= maxDetail {
			break
		}
		detail.WriteRune(char)
	}
	out := detail.String()
	if len(out) > maxDetail {
		out = out[:maxDetail]
	}
	return out
}
