package model

import "time"

// Body retention (docs/COMPLIANCE.md §3): message bodies are purged once
// their retention has passed; the ledger metadata remains.
const (
	// DefaultTxBodyPurgeDays is the retention of transactional bodies of an
	// organization that did not choose one (organizations.tx_body_purge_days).
	DefaultTxBodyPurgeDays = 30
	// MaxBodyRetentionDays is the hard ceiling: no body is kept longer, even
	// for a message still waiting for delivery. It is also the most an
	// organization may choose for transactional bodies and the retention of
	// marketing bodies.
	MaxBodyRetentionDays = 90
)

// ValidTxBodyPurgeDays reports whether days is an allowed per-organization
// transactional body retention (0 to MaxBodyRetentionDays).
func ValidTxBodyPurgeDays(days int) bool { return days >= 0 && days <= MaxBodyRetentionDays }

// BodyRetentionDays is the retention of a body of stream for an
// organization whose transactional retention is txDays.
func BodyRetentionDays(stream Stream, txDays int) int {
	if stream == StreamMarketing {
		return MaxBodyRetentionDays
	}
	return min(max(txDays, 0), MaxBodyRetentionDays)
}

// retentionDay is one day of retention: 24 hours, whatever the time zone.
const retentionDay = 24 * time.Hour

// BodyPurgeDue reports whether the body of a message of stream created at
// createdAt may be purged at now. It is due once its retention
// (BodyRetentionDays, in periods of 24 hours) has passed and no recipient is still waiting for
// delivery (pending), and in any case once MaxBodyRetentionDays have passed.
func BodyPurgeDue(stream Stream, createdAt, now time.Time, txDays int, pending bool) bool {
	if !createdAt.After(now.Add(-MaxBodyRetentionDays * retentionDay)) {
		return true
	}
	return !pending && !createdAt.After(now.Add(-time.Duration(BodyRetentionDays(stream, txDays))*retentionDay))
}

// Pending reports whether a recipient in status s is still waiting for
// delivery by the core (queued or deferred): its message's body is still
// needed.
func (s RecipientStatus) Pending() bool { return s == RecipientQueued || s == RecipientDeferred }

// PurgeCandidate is a message whose body is due for purging
// (ports.RetentionStore.ListPurgeableBodies). It carries identifiers only.
type PurgeCandidate struct {
	// OrgID is the owning organization.
	OrgID OrgID
	// MessageID is the message.
	MessageID MessageID
	// Stream is the message's stream.
	Stream Stream
	// BlobKey is the content's key in the ports.BlobStore.
	BlobKey string
}
