package rpc

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// ToConnect maps a use-case error to a *connect.Error carrying an ErrorInfo
// reason (go-service skill), so every adapter can translate it to HTTP, SMTP
// or MCP. Infrastructure failures become INTERNAL with a generic message: the
// cause is logged by the caller, never sent to the client. A nil error stays
// nil and an existing *connect.Error is returned unchanged.
func ToConnect(err error) error {
	if err == nil {
		return nil
	}
	if cerr := new(connect.Error); errors.As(err, &cerr) {
		return cerr
	}
	if rej := new(model.RejectionError); errors.As(err, &rej) {
		if _, known := reason.Parse(string(rej.Reason)); known {
			return reason.NewError(rej.Reason, rej.Message, rej.Metadata)
		}
		return reason.Errorf(reason.Internal, "internal error")
	}
	if ve := new(model.ValidationError); errors.As(err, &ve) {
		return reason.NewError(reason.InvalidArgument, ve.Error(), map[string]string{"field": ve.Field})
	}
	for _, m := range sentinels {
		if errors.Is(err, m.err) {
			return reason.Errorf(m.reason, m.msg)
		}
	}
	switch {
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, errors.New("request canceled"))
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("deadline exceeded"))
	default:
		return reason.Errorf(reason.Internal, "internal error")
	}
}

var sentinels = []struct {
	err    error
	reason reason.Reason
	msg    string
}{
	{model.ErrUnauthenticated, reason.Unauthenticated, "missing, invalid or revoked credential"},
	{model.ErrPermissionDenied, reason.UnauthorizedScope, "the credential lacks a required scope or binding"},
	{model.ErrIdempotencyConflict, reason.IdempotencyConflict, "the idempotency key was used with a different request"},
	{model.ErrLeaseStale, reason.LeaseStale, "the lease epoch is stale"},
	{model.ErrScheduleState, reason.ScheduleState, "the schedule status does not allow this change"},
	{model.ErrCampaignState, reason.CampaignState, "the campaign status does not allow this change"},
	{model.ErrNotFound, reason.NotFound, "not found"},
	{model.ErrConflict, reason.AlreadyExists, "already exists"},
	{model.ErrInvalid, reason.InvalidArgument, "invalid argument"},
	{model.ErrUnavailable, reason.Unavailable, "temporarily unavailable, retry later"},
}
