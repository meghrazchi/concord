package model

import "time"

// Stream separates transactional from marketing traffic.
type Stream string

// Streams. StreamAll is only meaningful for suppressions and filters.
const (
	StreamAll           Stream = ""
	StreamTransactional Stream = "transactional"
	StreamMarketing     Stream = "marketing"
)

// Valid reports whether s is a concrete stream (not StreamAll).
func (s Stream) Valid() bool { return s == StreamTransactional || s == StreamMarketing }

// MessageSource is the entry point a message came through.
type MessageSource string

// Message sources.
const (
	SourceREST      MessageSource = "rest"
	SourceSMTP      MessageSource = "smtp"
	SourceMCP       MessageSource = "mcp"
	SourceWebmail   MessageSource = "webmail"
	SourceScheduler MessageSource = "scheduler"
)

// RecipientType is the header a recipient was addressed in.
type RecipientType string

// Recipient types. RecipientEnvelope is used for raw SMTP submissions.
const (
	RecipientTo       RecipientType = "to"
	RecipientCc       RecipientType = "cc"
	RecipientBcc      RecipientType = "bcc"
	RecipientEnvelope RecipientType = "envelope"
)

// RecipientStatus is the latest delivery state of one recipient.
type RecipientStatus string

// Recipient states (PLAN.md §3 message_recipients.status).
const (
	RecipientQueued     RecipientStatus = "queued"
	RecipientSent       RecipientStatus = "sent"
	RecipientDelivered  RecipientStatus = "delivered"
	RecipientDeferred   RecipientStatus = "deferred"
	RecipientBounced    RecipientStatus = "bounced"
	RecipientComplained RecipientStatus = "complained"
	RecipientSuppressed RecipientStatus = "suppressed"
	RecipientRejected   RecipientStatus = "rejected"
)

// Valid reports whether s is a known status.
func (s RecipientStatus) Valid() bool {
	switch s {
	case RecipientQueued, RecipientSent, RecipientDelivered, RecipientDeferred,
		RecipientBounced, RecipientComplained, RecipientSuppressed, RecipientRejected:
		return true
	default:
		return false
	}
}

// Recipient is one recipient of a message and its delivery state.
type Recipient struct {
	// Email is the normalized address.
	Email string
	// Type is the header the recipient was addressed in.
	Type RecipientType
	// Status is the latest delivery state.
	Status RecipientStatus
	// LastSMTPCode is the last reply code from the receiving server (0 if none).
	LastSMTPCode int
	// LastEventAt is the time of the latest event (zero before the first).
	LastEventAt time.Time
}

// Message is the ledger entry of an accepted message. Content (subject, body)
// is not part of the ledger; only a hash of the subject is kept.
type Message struct {
	// ID is the message ID.
	ID MessageID
	// OrgID is the owning organization.
	OrgID OrgID
	// DomainID is the sending domain.
	DomainID DomainID
	// CredentialID is the credential that submitted the message.
	CredentialID CredentialID
	// Stream is the traffic stream.
	Stream Stream
	// Source is the entry point.
	Source MessageSource
	// IdempotencyKey is the caller's idempotency key.
	IdempotencyKey string
	// From is the sender address.
	From string
	// SubjectSHA256 is the SHA-256 of the subject (optional).
	SubjectSHA256 []byte
	// Recipients are the recipients and their states.
	Recipients []Recipient
	// Tags are caller-supplied tags.
	Tags []string
	// SizeBytes is the size of the assembled message.
	SizeBytes int64
	// BlobKey locates the assembled MIME in the ports.BlobStore (empty when
	// the content was not retained).
	BlobKey string
	// CreatedAt is the intake time.
	CreatedAt time.Time
}

// EventType is the kind of a delivery event.
type EventType string

// Event types.
const (
	EventQueued       EventType = "queued"
	EventSent         EventType = "sent"
	EventDelivered    EventType = "delivered"
	EventDeferred     EventType = "deferred"
	EventBounced      EventType = "bounced"
	EventComplained   EventType = "complained"
	EventUnsubscribed EventType = "unsubscribed"
	EventOpened       EventType = "opened"
	EventClicked      EventType = "clicked"
	EventRejected     EventType = "rejected"
	EventSuppressed   EventType = "suppressed"
)

// RecipientStatus returns the recipient state an event moves a recipient to,
// and false for events that do not change it (opens, clicks, unsubscribes).
func (t EventType) RecipientStatus() (RecipientStatus, bool) {
	switch t {
	case EventQueued:
		return RecipientQueued, true
	case EventSent:
		return RecipientSent, true
	case EventDelivered:
		return RecipientDelivered, true
	case EventDeferred:
		return RecipientDeferred, true
	case EventBounced:
		return RecipientBounced, true
	case EventComplained:
		return RecipientComplained, true
	case EventRejected:
		return RecipientRejected, true
	case EventSuppressed:
		return RecipientSuppressed, true
	default:
		return "", false
	}
}

// Event is one entry of a message's delivery timeline.
type Event struct {
	// ID is the event ID.
	ID EventID
	// OrgID is the owning organization.
	OrgID OrgID
	// MessageID is the message the event belongs to.
	MessageID MessageID
	// Type is the event type.
	Type EventType
	// Recipient is the recipient address (empty for message-level events).
	Recipient string
	// SMTPCode is the receiving server's reply code (0 if none).
	SMTPCode int
	// Detail is a short diagnostic without message content.
	Detail string
	// OccurredAt is when the event happened.
	OccurredAt time.Time
}
