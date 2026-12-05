// Package mailq is the shared contract of the outbound mail queue on NATS
// JetStream (ADR-004, PLAN.md §4): stream and subject names, the queue entry
// envelope, stream provisioning and the client connection. The Mail Core's
// "nats" dispatch driver publishes with it and concord-worker consumes with
// it, so both sides agree on one definition without the worker importing the
// core (ADR-013).
//
// Subjects carry the organization as a token so consumers can be filtered
// per tenant (fair share):
//
//	CONCORD_TX   tx.instant.<org_id>
//	CONCORD_MKT  mkt.batch.<org_id>.<campaign_id>   (campaign "none" until campaigns exist)
//	CONCORD_DLQ  dlq.<lane>.<org_id>                 (entries the worker gave up on)
//
// An entry carries identifiers only, never message content or recipients.
package mailq

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Stream names.
const (
	StreamTx  = "CONCORD_TX"
	StreamMkt = "CONCORD_MKT"
	StreamDLQ = "CONCORD_DLQ"
)

// Lane is a queue lane; its values equal the Mail Core stream names.
type Lane string

// Lanes.
const (
	LaneTx  Lane = "transactional"
	LaneMkt Lane = "marketing"
)

// Lanes lists every lane, transactional first.
var Lanes = []Lane{LaneTx, LaneMkt}

// NoCampaign is the campaign token of marketing entries without a campaign.
const NoCampaign = "none"

// maxToken bounds one subject token (identifiers are far shorter).
const maxToken = 128

// ErrInvalid reports a malformed lane, identifier or envelope.
var ErrInvalid = errors.New("mailq: invalid")

// MaxDeliverCallTimeout bounds one DeliveryService.DeliverMessage call.
// concord-worker refuses a longer CONCORD_WORKER_CALL_TIMEOUT, and the core
// serves DeliveryService with a write deadline beyond it, so a slow delivery
// is never cut short by the core's server timeouts.
const MaxDeliverCallTimeout = 5 * time.Minute

// Valid reports whether l is a known lane.
func (l Lane) Valid() bool { return l == LaneTx || l == LaneMkt }

// Short is the lane's short name used in consumer names and metrics ("tx",
// "mkt").
func (l Lane) Short() string {
	if l == LaneTx {
		return "tx"
	}
	return "mkt"
}

// Stream returns the JetStream stream of the lane.
func (l Lane) Stream() string {
	if l == LaneTx {
		return StreamTx
	}
	return StreamMkt
}

// Wildcard is the subject filter of every entry of the lane.
func (l Lane) Wildcard() string {
	if l == LaneTx {
		return "tx.instant.*"
	}
	return "mkt.batch.*.*"
}

// ValidToken reports whether s can be used as one NATS subject token: not
// empty, at most 128 bytes, printable ASCII without '.', '*', '>' or spaces.
func ValidToken(s string) bool {
	if s == "" || len(s) > maxToken {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if c <= ' ' || c >= 0x7f || c == '.' || c == '*' || c == '>' {
			return false
		}
	}
	return true
}

// Subject returns the subject of an entry of org on lane.
func Subject(l Lane, org string) (string, error) {
	if !l.Valid() || !ValidToken(org) {
		return "", fmt.Errorf("%w: lane %q or organization token", ErrInvalid, string(l))
	}
	if l == LaneTx {
		return "tx.instant." + org, nil
	}
	return "mkt.batch." + org + "." + NoCampaign, nil
}

// OrgFilter returns the subject filter of every entry of org on lane.
func OrgFilter(l Lane, org string) string {
	if l == LaneTx {
		return "tx.instant." + org
	}
	return "mkt.batch." + org + ".*"
}

// OrgFromSubject returns the organization token of a lane subject.
func OrgFromSubject(l Lane, subject string) (string, bool) {
	parts := strings.Split(subject, ".")
	switch {
	case l == LaneTx && len(parts) == 3 && parts[0] == "tx" && parts[1] == "instant":
	case l == LaneMkt && len(parts) == 4 && parts[0] == "mkt" && parts[1] == "batch":
	default:
		return "", false
	}
	if !ValidToken(parts[2]) {
		return "", false
	}
	return parts[2], true
}

// DLQSubject returns the dead-letter subject of an entry of org on lane.
func DLQSubject(l Lane, org string) string { return "dlq." + l.Short() + "." + org }

// MaxEnvelopeBytes bounds an encoded envelope.
const MaxEnvelopeBytes = 1024

// Envelope is the body of a queue entry.
type Envelope struct {
	// OrgID owns the message.
	OrgID string `json:"org_id"`
	// MessageID is the message to deliver; it is also the Nats-Msg-Id.
	MessageID string `json:"message_id"`
	// Lane is the stream of the message.
	Lane Lane `json:"stream"`
}

// Validate checks the identifiers and the lane.
func (e Envelope) Validate() error {
	if !e.Lane.Valid() || !ValidToken(e.OrgID) || !ValidToken(e.MessageID) {
		return fmt.Errorf("%w: envelope", ErrInvalid)
	}
	return nil
}

// Marshal validates and encodes e.
func (e Envelope) Marshal() ([]byte, error) {
	if err := e.Validate(); err != nil {
		return nil, err
	}
	b, err := json.Marshal(e)
	if err != nil {
		return nil, fmt.Errorf("mailq: encode envelope: %w", err)
	}
	return b, nil
}

// Unmarshal decodes and validates an envelope; oversized, unknown-field
// and malformed bodies are ErrInvalid.
func Unmarshal(b []byte) (Envelope, error) {
	if len(b) > MaxEnvelopeBytes {
		return Envelope{}, fmt.Errorf("%w: envelope too large", ErrInvalid)
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	var e Envelope
	if err := dec.Decode(&e); err != nil {
		return Envelope{}, fmt.Errorf("%w: envelope: %w", ErrInvalid, err)
	}
	if dec.More() {
		return Envelope{}, fmt.Errorf("%w: trailing data", ErrInvalid)
	}
	if err := e.Validate(); err != nil {
		return Envelope{}, err
	}
	return e, nil
}
