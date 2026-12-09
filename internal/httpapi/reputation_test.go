package httpapi_test

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var repAt = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

func (f *fakeCore) GetReputation(_ context.Context, r *connect.Request[corev1.GetReputationRequest]) (*connect.Response[corev1.GetReputationResponse], error) {
	if err := f.record("GetReputation", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	counts := &corev1.OutcomeCounts{Delivered: 190, Bounced: 10, HardBounced: 10}
	return connect.NewResponse(&corev1.GetReputationResponse{
		Breakers: []*corev1.Breaker{
			{Scope: corev1.BreakerScope_BREAKER_SCOPE_ORGANIZATION, Stream: corev1.Stream_STREAM_TRANSACTIONAL, State: corev1.BreakerState_BREAKER_STATE_CLOSED},
			{
				Scope: corev1.BreakerScope_BREAKER_SCOPE_DOMAIN, Stream: corev1.Stream_STREAM_MARKETING,
				DomainId: "dom_1", DomainName: "acme.com", State: corev1.BreakerState_BREAKER_STATE_OPEN,
				Cause: corev1.BreakerCause_BREAKER_CAUSE_HARD_BOUNCE_RATE, SinceTime: timestamppb.New(repAt),
				CooldownEndTime: timestamppb.New(repAt.Add(time.Hour)), Trips: 1, ShortWindow: counts, LongWindow: counts,
			},
		},
		Volume:     &corev1.Breaker{Scope: corev1.BreakerScope_BREAKER_SCOPE_VOLUME, State: corev1.BreakerState_BREAKER_STATE_CLOSED},
		HourVolume: 40, VolumeLimit: 1000,
		Thresholds: &corev1.ReputationThresholds{
			ShortWindow: durationpb.New(5 * time.Minute), LongWindow: durationpb.New(24 * time.Hour),
			BounceWarnRate: 0.02, BounceTripRate: 0.04, ComplaintWarnRate: 0.0005, ComplaintTripRate: 0.0008,
			MinAttempts: 100, MinDelivered: 1000, HalfOpenHourlyLimit: 100,
		},
		ComputeTime: timestamppb.New(repAt),
	}), nil
}

func TestGetReputation(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, nil)
	w := do(t, api, reqSpec{method: "GET", path: "/v1/reputation"})
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, "GetReputation", f.last().method)
	body := decode(t, w)
	breakers, ok := body["breakers"].([]any)
	require.True(t, ok)
	require.Len(t, breakers, 2)
	closed, ok := breakers[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "organization", closed["scope"])
	assert.Equal(t, "transactional", closed["stream"])
	assert.Equal(t, "closed", closed["state"])
	assert.Nil(t, closed["cause"])
	assert.Nil(t, closed["since"])
	assert.Nil(t, closed["domain_id"])
	open, ok := breakers[1].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "domain", open["scope"])
	assert.Equal(t, "acme.com", open["domain_name"])
	assert.Equal(t, "open", open["state"])
	assert.Equal(t, "hard_bounce_rate", open["cause"])
	assert.Equal(t, "2026-12-05T11:00:00Z", open["cooldown_until"])
	assert.InDelta(t, 1, open["trips"], 0)
	short, ok := open["short_window"].(map[string]any)
	require.True(t, ok)
	assert.InDelta(t, 10, short["hard_bounced"], 0)
	vol, ok := body["volume"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "volume", vol["scope"])
	assert.Equal(t, "all", vol["stream"])
	assert.InDelta(t, 1000, body["volume_limit"], 0)
	th, ok := body["thresholds"].(map[string]any)
	require.True(t, ok)
	assert.InDelta(t, 300, th["short_window_seconds"], 0)
	assert.InDelta(t, 0.04, th["bounce_trip_rate"], 1e-12)
	assert.Equal(t, "2026-12-05T10:00:00Z", body["computed_at"])
}

func TestGetReputationErrors(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, nil)
	w := do(t, api, reqSpec{method: "GET", path: "/v1/reputation", noAuth: true})
	assert.Equal(t, 401, w.Code)
	assert.Zero(t, f.callCount())
	f.setFail(reason.Errorf(reason.UnauthorizedScope, "missing analytics:read"))
	w = do(t, api, reqSpec{method: "GET", path: "/v1/reputation"})
	assert.Equal(t, 403, w.Code)
}

func TestSendingPausedNamesTheBreaker(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	core.setFail(reason.NewError(reason.SendingPaused, "paused", map[string]string{
		"retry_after": "600", "breaker_scope": "domain", "breaker_cause": "complaint_rate",
	}))
	w := do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1"})
	require.Equal(t, 429, w.Code)
	assert.Equal(t, "600", w.Header().Get("Retry-After"))
	p := decode(t, w)
	assert.Equal(t, "SENDING_PAUSED", p["reason"])
	assert.Equal(t, "domain", p["breaker_scope"])
	assert.Equal(t, "complaint_rate", p["breaker_cause"])

	core.setFail(reason.NewError(reason.SendingPaused, "", map[string]string{"breaker_scope": "<b>x</b>"}))
	w = do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1"})
	assert.NotContains(t, decode(t, w), "breaker_scope", "only code-shaped values are copied")
}
