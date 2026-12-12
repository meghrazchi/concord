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

// stage orders the recipient lifecycle: waiting for the core (queued,
// deferred), handed to the next hop (sent), and settled (every other state).
func (s RecipientStatus) stage() int {
	switch s {
	case "", RecipientQueued, RecipientDeferred:
		return 0
	case RecipientSent:
		return 1
	default:
		return 2
	}
}

// Replaces reports whether an event moving a recipient to s may replace
// its current status cur: a recipient never moves back to an earlier stage.
// A delivery or bounce the MTA reports before the dispatcher records "sent"
// stays settled, and an MTA deferral of a recipient it already holds keeps
// it "sent", so the outbox does not inject it again. Within a stage the
// later event wins (the stores compare times).
func (s RecipientStatus) Replaces(cur RecipientStatus) bool {
	return s.stage() >= cur.stage()
}

// RecipientStatuses lists every recipient status.
func RecipientStatuses() []RecipientStatus {
	return []RecipientStatus{
		RecipientQueued, RecipientSent, RecipientDelivered, RecipientDeferred,
		RecipientBounced, RecipientComplained, RecipientSuppressed, RecipientRejected,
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
	// Tracking is the sender's choice of click and open tracking for this
	// message: nil follows the stream (marketing is tracked when its domain
	// enabled tracking, transactional never is), true asks for tracking and
	// false switches it off. It never turns tracking on for a domain that
	// has not enabled it.
	Tracking *bool
	// SizeBytes is the size of the assembled message.
	SizeBytes int64
	// BlobKey locates the assembled MIME in the ports.BlobStore (empty when
	// the content was not retained or has been purged).
	BlobKey string
	// CreatedAt is the intake time.
	CreatedAt time.Time
	// BodyPurgedAt is when the retention purge removed the content (zero
	// while it is kept). Only ports.RetentionStore.MarkBodyPurged sets it;
	// CreateMessage ignores it.
	BodyPurgedAt time.Time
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
