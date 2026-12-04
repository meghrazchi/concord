package model

import "time"

// SuppressionReason says why an address is suppressed.
type SuppressionReason string

// Suppression reasons (PLAN.md §3 suppression_list.reason).
const (
	SuppressHardBounce   SuppressionReason = "hard_bounce"
	SuppressComplaint    SuppressionReason = "complaint"
	SuppressUnsubscribed SuppressionReason = "unsubscribed"
	SuppressVirusSender  SuppressionReason = "virus_sender"
	SuppressManual       SuppressionReason = "manual"
)

// Valid reports whether r is a known reason.
func (r SuppressionReason) Valid() bool {
	switch r {
	case SuppressHardBounce, SuppressComplaint, SuppressUnsubscribed, SuppressVirusSender, SuppressManual:
		return true
	default:
		return false
	}
}

// Suppression is one tenant suppression-list entry. An entry whose Stream is
// StreamAll applies to every stream.
type Suppression struct {
	// ID is the entry ID.
	ID SuppressionID
	// OrgID is the owning organization.
	OrgID OrgID
	// Email is the normalized address (see NormalizeEmail).
	Email string
	// Reason is why the address is suppressed.
	Reason SuppressionReason
	// Stream is the stream the entry applies to (StreamAll for every stream).
	Stream Stream
	// Detail is an optional diagnostic without message content.
	Detail string
	// CreatedAt is the creation time.
	CreatedAt time.Time
}

// SuppressionFilter narrows ListSuppressions.
type SuppressionFilter struct {
	// Reason, when set, keeps only entries with this reason.
	Reason SuppressionReason
}
