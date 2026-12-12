package model

import (
	"errors"
	"fmt"

	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Sentinel errors returned across port boundaries. Drivers translate their
// own errors into these (for example a unique violation becomes ErrConflict)
// and may wrap them with context; compare with errors.Is.
var (
	// ErrNotFound: the entity does not exist or belongs to another
	// organization. Stores never distinguish the two.
	ErrNotFound = errors.New("not found")
	// ErrConflict: the entity already exists or a uniqueness rule is violated.
	ErrConflict = errors.New("conflict")
	// ErrInvalid: an input value is malformed or out of range.
	ErrInvalid = errors.New("invalid argument")
	// ErrIdempotencyConflict: an idempotency key was reused with a different
	// request.
	ErrIdempotencyConflict = errors.New("idempotency key reused with a different request")
	// ErrUnauthenticated: the credential is missing, malformed, unknown or
	// revoked.
	ErrUnauthenticated = errors.New("unauthenticated")
	// ErrPermissionDenied: the principal lacks a required scope or binding.
	ErrPermissionDenied = errors.New("permission denied")
	// ErrUnavailable: a dependency is temporarily unavailable; retry later.
	ErrUnavailable = errors.New("unavailable")
	// ErrInconsistent: the authoritative nameservers of a zone gave different
	// answers for one name (see InconsistentError).
	ErrInconsistent = errors.New("nameservers disagree")
)

// InconsistentError reports that the authoritative nameservers of a zone
// disagree about a name. It matches ErrInconsistent and also ErrUnavailable,
// so a caller that does not know the distinction treats it as a lookup that
// cannot be trusted now, never as a missing record.
type InconsistentError struct {
	// Servers are the nameserver host names whose answer differs from the
	// answer most nameservers gave, sorted.
	Servers []string
}

func (e *InconsistentError) Error() string {
	return fmt.Sprintf("nameservers disagree: %d of them differ from the rest", len(e.Servers))
}

// Is makes errors.Is(err, ErrInconsistent) and errors.Is(err, ErrUnavailable)
// true.
func (e *InconsistentError) Is(target error) bool {
	return target == ErrInconsistent || target == ErrUnavailable
}

// ValidationError reports which field is invalid and why. It matches
// ErrInvalid with errors.Is. Messages must not echo secret values.
type ValidationError struct {
	// Field is the request field name, for example "to[2]".
	Field string
	// Reason is a short human-readable explanation.
	Reason string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("invalid %s: %s", e.Field, e.Reason)
}

// Is makes errors.Is(err, ErrInvalid) true.
func (e *ValidationError) Is(target error) bool { return target == ErrInvalid }

// Invalid returns a *ValidationError.
func Invalid(field, why string) error { return &ValidationError{Field: field, Reason: why} }

// RejectionError is a refusal with a stable reason code (internal/platform/reason)
// that every adapter maps to HTTP, SMTP and MCP: policy gates, quotas,
// suppressions. Message is safe to show to the caller and must not contain
// secrets or message content.
type RejectionError struct {
	// Reason is the stable reason code.
	Reason reason.Reason
	// Message explains the refusal and how to fix it (empty: the reason's
	// default fix).
	Message string
	// Metadata carries machine-readable details (for example retry_after).
	Metadata map[string]string
}

func (r *RejectionError) Error() string {
	if r.Message == "" {
		return string(r.Reason)
	}
	return string(r.Reason) + ": " + r.Message
}

// Reject returns a *RejectionError.
func Reject(r reason.Reason, msg string) *RejectionError {
	return &RejectionError{Reason: r, Message: msg}
}
