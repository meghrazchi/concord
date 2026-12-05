package rpc_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestToConnect(t *testing.T) {
	t.Parallel()
	existing := connect.NewError(connect.CodeAborted, errors.New("x"))
	tests := []struct {
		name     string
		err      error
		code     connect.Code
		reason   reason.Reason
		metadata map[string]string
		hidden   string
	}{
		{"not found", fmt.Errorf("get: %w", model.ErrNotFound), connect.CodeNotFound, reason.NotFound, nil, "get:"},
		{"conflict", model.ErrConflict, connect.CodeAlreadyExists, reason.AlreadyExists, nil, ""},
		{"invalid", model.ErrInvalid, connect.CodeInvalidArgument, reason.InvalidArgument, nil, ""},
		{"validation", fmt.Errorf("x: %w", model.Invalid("to[2]", "bad address")), connect.CodeInvalidArgument, reason.InvalidArgument, map[string]string{"field": "to[2]"}, ""},
		{"idempotency", model.ErrIdempotencyConflict, connect.CodeAborted, reason.IdempotencyConflict, nil, ""},
		{"unauthenticated", model.ErrUnauthenticated, connect.CodeUnauthenticated, reason.Unauthenticated, nil, ""},
		{"permission", model.ErrPermissionDenied, connect.CodePermissionDenied, reason.UnauthorizedScope, nil, ""},
		{"unavailable", model.ErrUnavailable, connect.CodeUnavailable, reason.Unavailable, nil, ""},
		{
			"rejection", fmt.Errorf("policy: %w", &model.RejectionError{Reason: reason.RateLimited, Message: "slow down", Metadata: map[string]string{"retry_after": "30"}}),
			connect.CodeResourceExhausted, reason.RateLimited,
			map[string]string{"retry_after": "30"},
			"",
		},
		{"unknown rejection", model.Reject("NOPE", "x"), connect.CodeInternal, reason.Internal, nil, "NOPE"},
		{"infrastructure", errors.New("pq: password=hunter2 failed"), connect.CodeInternal, reason.Internal, nil, "hunter2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := rpc.ToConnect(tt.err)
			var cerr *connect.Error
			require.ErrorAs(t, err, &cerr)
			assert.Equal(t, tt.code, cerr.Code())
			r, md, ok := reason.FromError(err)
			require.True(t, ok)
			assert.Equal(t, tt.reason, r)
			for k, v := range tt.metadata {
				assert.Equal(t, v, md[k])
			}
			if tt.hidden != "" {
				assert.NotContains(t, cerr.Message(), tt.hidden, "internal detail must not leak")
			}
		})
	}

	require.NoError(t, rpc.ToConnect(nil))
	assert.Same(t, existing, rpc.ToConnect(fmt.Errorf("wrapped: %w", existing)))
	var cerr *connect.Error
	require.ErrorAs(t, rpc.ToConnect(context.Canceled), &cerr)
	assert.Equal(t, connect.CodeCanceled, cerr.Code())
	require.ErrorAs(t, rpc.ToConnect(context.DeadlineExceeded), &cerr)
	assert.Equal(t, connect.CodeDeadlineExceeded, cerr.Code())
}

func TestRejectionError(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "SUPPRESSED", model.Reject(reason.Suppressed, "").Error())
	assert.Equal(t, "SUPPRESSED: on list", model.Reject(reason.Suppressed, "on list").Error())
}
