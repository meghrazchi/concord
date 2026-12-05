package model

import "time"

// OutboxEntry is a stored message waiting to be handed to the delivery
// pipeline (transactional outbox, ADR-010). It is written in the same
// transaction as the message, so an accepted message is never lost when the
// queue is down, and removed once the message has been dispatched.
type OutboxEntry struct {
	// OrgID is the owning organization.
	OrgID OrgID
	// MessageID is the message to dispatch; at most one entry per message.
	// It doubles as the queue's de-duplication ID (NATS Msg-Id).
	MessageID MessageID
	// Stream selects the queue (transactional or marketing).
	Stream Stream
	// CreatedAt is the enqueue time; entries are claimed oldest first.
	CreatedAt time.Time
	// Attempts counts how often the entry was claimed.
	Attempts int
	// LeaseUntil is the end of the current claim; the entry can be claimed
	// again once it has passed. Zero when never claimed.
	LeaseUntil time.Time
}
