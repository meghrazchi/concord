package model

import (
	"crypto/sha256"
	"time"
)

// IdempotencyTTL is how long a completed idempotent result is replayed,
// counted from completion (docs/API.md §2).
const IdempotencyTTL = 24 * time.Hour

// IdempotencyLease is how long a reservation blocks duplicates while its
// request runs. It must exceed the longest request deadline; after it a
// crashed or hung request no longer blocks retries.
const IdempotencyLease = 5 * time.Minute

// MaxIdempotencyKeyLen bounds idempotency keys.
const MaxIdempotencyKeyLen = 255

// IdempotencyState is the state of an idempotency record.
type IdempotencyState string

// Idempotency states.
const (
	// IdempotencyInProgress: a request holding the key is being processed.
	IdempotencyInProgress IdempotencyState = "in_progress"
	// IdempotencyCompleted: the response is stored and is replayed.
	IdempotencyCompleted IdempotencyState = "completed"
)

// RequestHash is the SHA-256 of a canonical encoding of a request, used to
// detect reuse of an idempotency key with a different request.
type RequestHash [sha256.Size]byte

// IdempotencyRecord is a reserved or completed idempotency key. Keys are
// scoped by organization and operation (for example "SendMessage").
type IdempotencyRecord struct {
	// OrgID scopes the key to one organization.
	OrgID OrgID
	// Operation scopes the key to one RPC.
	Operation string
	// Key is the caller's idempotency key.
	Key string
	// RequestHash fingerprints the request that reserved the key.
	RequestHash RequestHash
	// State is in progress or completed.
	State IdempotencyState
	// ResourceID is the ID of the created resource (set on completion).
	ResourceID string
	// Response is the encoded response replayed for duplicates (set on
	// completion).
	Response []byte
	// CreatedAt is the reservation time. Together with the scope and
	// RequestHash it identifies one reservation (see SameReservation).
	CreatedAt time.Time
	// ExpiresAt is the end of the reservation lease while in progress, and
	// the end of the replay retention once completed. An expired record is
	// treated as absent.
	ExpiresAt time.Time
}

// Expired reports whether the record has expired at now.
func (r IdempotencyRecord) Expired(now time.Time) bool { return !now.Before(r.ExpiresAt) }

// SameReservation reports whether r and other are the same reservation: same
// scope, request hash and reservation time. It fences a request whose lease
// ran out and whose key was taken over by a retry.
func (r IdempotencyRecord) SameReservation(other IdempotencyRecord) bool {
	return r.OrgID == other.OrgID && r.Operation == other.Operation && r.Key == other.Key &&
		r.RequestHash == other.RequestHash && r.CreatedAt.Equal(other.CreatedAt)
}

// ValidateIdempotencyKey checks that key is 1-255 printable ASCII characters.
func ValidateIdempotencyKey(key string) error {
	if key == "" || len(key) > MaxIdempotencyKeyLen {
		return Invalid("idempotency_key", "must be 1-255 characters")
	}
	for i := range len(key) {
		if key[i] < 0x21 || key[i] > 0x7e {
			return Invalid("idempotency_key", "must be printable ASCII without spaces")
		}
	}
	return nil
}
