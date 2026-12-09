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

func TestInvokeDeliverabilityHealth(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	res := e.invoke(t, "deliverability.health", `{}`)
	require.False(t, res.IsError, res.Fix)
	out := asMap(t, res.Content)
	assert.Equal(t, "healthy", out["status"])
	breakers, ok := out["breakers"].([]any)
	require.True(t, ok)
	require.Len(t, breakers, 3)
	vol, ok := breakers[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "volume", vol["scope"])
	assert.Equal(t, "all", vol["stream"])
	th, ok := out["thresholds"].(map[string]any)
	require.True(t, ok)
	assert.InDelta(t, 0.04, th["bounce_trip_rate"], 1e-12)
}

func TestInvokeDeliverabilityHealthStatus(t *testing.T) {
	t.Parallel()
	until := time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC)
	breaker := func(state corev1.BreakerState, review bool) *corev1.Breaker {
		return &corev1.Breaker{
			Scope: corev1.BreakerScope_BREAKER_SCOPE_DOMAIN, Stream: corev1.Stream_STREAM_MARKETING,
			DomainId: "dom_a", DomainName: "example.com", State: state, ReviewRequired: review,
			Cause: corev1.BreakerCause_BREAKER_CAUSE_COMPLAINT_RATE, CooldownEndTime: timestamppb.New(until),
			ShortWindow: &corev1.OutcomeCounts{Delivered: 1000, Complained: 2},
		}
	}
	for want, breaker := range map[string]*corev1.Breaker{
		"warning":    breaker(corev1.BreakerState_BREAKER_STATE_WARNING, false),
		"recovering": breaker(corev1.BreakerState_BREAKER_STATE_HALF_OPEN, false),
		"paused":     breaker(corev1.BreakerState_BREAKER_STATE_OPEN, false),
		"held":       breaker(corev1.BreakerState_BREAKER_STATE_OPEN, true),
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, func(c *toolstest.Core) {
				c.Reputation = &corev1.GetReputationResponse{
					Breakers: []*corev1.Breaker{
						{Scope: corev1.BreakerScope_BREAKER_SCOPE_ORGANIZATION, State: corev1.BreakerState_BREAKER_STATE_CLOSED},
						breaker,
					},
				}
			})
			res := e.invoke(t, "deliverability.health", `{}`)
			require.False(t, res.IsError, res.Fix)
			out := asMap(t, res.Content)
			assert.Equal(t, want, out["status"])
			breakers, ok := out["breakers"].([]any)
			require.True(t, ok)
			require.Len(t, breakers, 2, "no volume breaker in the report")
			d, ok := breakers[1].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, "example.com", d["domain"])
			assert.Equal(t, "complaint_rate", d["cause"])
			assert.Equal(t, "2026-12-05T11:00:00Z", d["cooldown_until"])
			short, ok := d["last_5_minutes"].(map[string]any)
			require.True(t, ok)
			assert.InDelta(t, 2, short["complained"], 0)
		})
	}
}

func TestInvokeDeliverabilityHealthRefusals(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	res := e.invoke(t, "deliverability.health", `{"org_id":"org_x"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason)

	noScope := newEnv(t, nil, "usage:read", "audit:write")
	res = noScope.invoke(t, "deliverability.health", `{}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.UnauthorizedScope, res.Reason)
	assert.Contains(t, res.Fix, "analytics:read")
}
