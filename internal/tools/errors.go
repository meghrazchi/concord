package tools

import (
	"context"
	"errors"
	"strconv"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Reason codes used by the tools layer itself (aliases of the shared table).
const (
	ReasonOK              reason.Reason = "OK"
	ReasonInvalidArgument               = reason.InvalidArgument
	ReasonNotFound                      = reason.NotFound
	ReasonUnauthorized                  = reason.UnauthorizedScope
	ReasonUnavailable                   = reason.Unavailable
	ReasonUnauthenticated               = reason.Unauthenticated
	ReasonInternal                      = reason.Internal
)

// ToolError is a tool failure reported to the model as is_error with a
// stable reason and a fix sentence. Fix never contains secrets, stack traces
// or internal messages.
type ToolError struct {
	// Reason is a code from the shared reason table.
	Reason reason.Reason
	// Fix is a human-readable sentence telling the caller what to do.
	Fix string
	// RetryAfter is the number of seconds to wait before retrying; 0 when
	// not applicable.
	RetryAfter int
}

// NewToolError returns a ToolError; an empty fix uses the table's default.
func NewToolError(r reason.Reason, fix string) *ToolError {
	if fix == "" {
		fix = reason.MustInfo(r).Fix
	}
	return &ToolError{Reason: r, Fix: fix}
}

// Error returns "<reason>: <fix>".
func (e *ToolError) Error() string { return string(e.Reason) + ": " + e.Fix }

// exposeCoreMessage lists the reasons whose Mail Core message is a
// caller-facing fix sentence. For the others (INTERNAL, UNAVAILABLE, …) the
// table's default fix is used so internal detail never reaches the model.
var exposeCoreMessage = map[reason.Reason]bool{
	reason.InvalidArgument: true, reason.InvalidRecipient: true, reason.MessageTooLarge: true,
	reason.NotFound: true, reason.AlreadyExists: true, reason.IdempotencyConflict: true,
	reason.DomainNotVerified: true, reason.DomainNotAligned: true, reason.DomainInUse: true, reason.TrackingNotReady: true, reason.Suppressed: true,
	reason.TemplateInvalid: true, reason.TemplateNotFound: true, reason.TemplateVariableMissing: true,
	reason.QuotaExceeded: true, reason.RateLimited: true, reason.SendingPaused: true,
	reason.MalwareDetected: true, reason.ContentRejected: true, reason.ComplianceMissing: true,
	reason.SpamScoreTooHigh: true, reason.UnauthorizedScope: true,
}

// maxFixLen caps a fix sentence taken from the core.
const maxFixLen = 500

// AsToolError converts any handler or core error into a ToolError.
func AsToolError(err error) *ToolError {
	if err == nil {
		return nil
	}
	if te, ok := errors.AsType[*ToolError](err); ok {
		return te
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return NewToolError(reason.Unavailable, "")
	}
	r, meta, ok := reason.FromError(err)
	if !ok {
		return NewToolError(reason.Internal, "")
	}
	toolErr := NewToolError(r, "")
	if exposeCoreMessage[r] {
		if cerr, isConnect := errors.AsType[*connect.Error](err); isConnect && cerr.Message() != "" {
			toolErr.Fix = truncate(cerr.Message(), maxFixLen)
		}
	}
	if s, has := meta["retry_after"]; has {
		if n, perr := strconv.Atoi(s); perr == nil && n > 0 {
			toolErr.RetryAfter = n
		}
	}
	return toolErr
}
