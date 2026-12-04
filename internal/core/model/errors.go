package model

import (
	"errors"
	"fmt"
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
)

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
func Invalid(field, reason string) error { return &ValidationError{Field: field, Reason: reason} }
