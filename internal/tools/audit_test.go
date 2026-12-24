package tools_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools/toolstest"
)

func TestInvokeAuditList(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, func(fake *toolstest.Core) {
		fake.AuditEvents = []*corev1.AuditEvent{{
			Id: "evt_1", ActorType: "user", ActorId: "usr_1", Action: "domain.create", ResultReason: "ok",
			OccurTime: timestamppb.New(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)),
		}}
	})
	res := testEnv.invoke(t, "audit.list", `{"action":"domain.","from":"2026-12-01T00:00:00Z","limit":10}`)
	require.False(t, res.IsError, res.Fix)
	events, ok := asMap(t, res.Content)["events"].([]any)
	require.True(t, ok)
	require.Len(t, events, 1)
	assert.Equal(t, "domain.create", asMap(t, events[0])["action"])
	assert.Equal(t, "2026-12-01T09:00:00Z", asMap(t, events[0])["occurred_at"])
}

func TestInvokeAuditListRefusals(t *testing.T) {
	t.Parallel()
	res := newEnv(t, nil).invoke(t, "audit.list", `{"to":"yesterday"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason)

	res = newEnv(t, nil, "usage:read").invoke(t, "audit.list", `{}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.UnauthorizedScope, res.Reason)
}
