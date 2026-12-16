package staff

import (
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

// InvalidError is a request the staff layer refuses before calling the core
// (HTTP 400, INVALID_ARGUMENT).
type InvalidError struct {
	// Field names the offending field.
	Field string
	// Message says what is wrong.
	Message string
}

// Error implements error.
func (e *InvalidError) Error() string { return "staff: " + e.Field + ": " + e.Message }

func invalid(field, message string) error {
	return &InvalidError{Field: field, Message: message}
}

// DeniedError is a call the staff member's role does not allow (HTTP 403).
type DeniedError struct {
	// Permission is what the call needed.
	Permission Permission
}

// Error implements error. It never names the staff member or the role.
func (e *DeniedError) Error() string {
	return "staff: permission " + string(e.Permission) + " required"
}

// ErrDenied matches every *DeniedError with errors.Is.
var ErrDenied = errors.New("staff: permission denied")

// Is makes errors.Is(err, ErrDenied) true for a *DeniedError.
func (e *DeniedError) Is(target error) bool { return target == ErrDenied }

var (
	// reasonPattern is the charset the core accepts for a reason: letters,
	// digits, spaces and . , ; : ! ? ( ) / _ # + - ' only, so it cannot hold
	// an email address or a free-form personal note.
	reasonPattern = regexp.MustCompile(`^[\p{L}\p{N} .,;:!?()/_#+'-]{1,200}$`)
	ticketPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._#/-]{0,63}$`)
	// idempotencyPattern bounds a client-chosen idempotency key.
	idempotencyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{8,128}$`)
	settingKeyPattern  = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)
	orgIDPattern       = regexp.MustCompile(`^org_[A-Za-z0-9_-]{1,64}$`)
	disputeIDPattern   = regexp.MustCompile(`^dsp_[A-Za-z0-9_-]{1,64}$`)
	creditEntryPattern = regexp.MustCompile(`^cre_[A-Za-z0-9_-]{1,64}$`)
	planNamePattern    = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
)

// Justification is why a write is made: both are required and audited.
type Justification struct {
	// Reason is 1 to 200 characters of the restricted charset.
	Reason string
	// Ticket is the support ticket reference.
	Ticket string
}

func (j Justification) validate() error {
	if !utf8.ValidString(j.Reason) || !reasonPattern.MatchString(j.Reason) || strings.TrimSpace(j.Reason) == "" {
		return invalid("reason", "is required: 1 to 200 characters of letters, digits, spaces and . , ; : ! ? ( ) / _ # + - ' only, with no personal data")
	}
	if !ticketPattern.MatchString(j.Ticket) {
		return invalid("ticket", "is required: a ticket reference of 1 to 64 letters, digits and . _ # / -")
	}
	return nil
}

func validateOrgID(id string) error {
	if !orgIDPattern.MatchString(id) {
		return invalid("organization_id", "must be an organization ID such as org_abc123")
	}
	return nil
}

func validateSettingKey(key string) error {
	if len(key) > 64 || !settingKeyPattern.MatchString(key) {
		return invalid("key", "must be a dotted setting key such as sending.daily_quota")
	}
	return nil
}

func validateIdempotencyKey(key string) error {
	if !idempotencyPattern.MatchString(key) {
		return invalid("idempotency_key", "is required: 8 to 128 letters, digits and . _ : -")
	}
	return nil
}
