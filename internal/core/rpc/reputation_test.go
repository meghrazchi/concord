package rpc_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/reputation"
)

func TestReputationRoundTrip(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	ctx := t.Context()
	page, err := stack.store.Stores().Domains.ListDomains(ctx, stack.orgA, model.PageRequest{Size: 10})
	require.NoError(t, err)
	var dom model.DomainID
	if len(page.Items) > 0 {
		dom = page.Items[0].ID
	}
	require.NoError(t, stack.rep.Observe(ctx, []reputation.Observation{{
		OrgID: stack.orgA, DomainID: dom, Stream: model.StreamMarketing,
		Counts: model.OutcomeCounts{Delivered: 190, Bounced: 10, HardBounced: 10},
	}}))
	_, err = stack.rep.Reset(ctx, model.VolumeSubject(stack.orgA), time.Hour)
	require.NoError(t, err)

	res, err := stack.reputation.GetReputation(ctx, identAuthed(stack.adminA, &corev1.GetReputationRequest{}))
	require.NoError(t, err)
	out := res.Msg
	require.GreaterOrEqual(t, len(out.GetBreakers()), 2)
	tx, mkt := out.GetBreakers()[0], out.GetBreakers()[1]
	assert.Equal(t, corev1.BreakerScope_BREAKER_SCOPE_ORGANIZATION, tx.GetScope())
	assert.Equal(t, corev1.BreakerState_BREAKER_STATE_CLOSED, tx.GetState())
	assert.Nil(t, tx.GetSinceTime())
	assert.Equal(t, corev1.Stream_STREAM_MARKETING, mkt.GetStream())
	assert.Equal(t, corev1.BreakerState_BREAKER_STATE_OPEN, mkt.GetState())
	assert.Equal(t, corev1.BreakerCause_BREAKER_CAUSE_HARD_BOUNCE_RATE, mkt.GetCause())
	assert.Equal(t, identEpoch.Add(time.Hour), mkt.GetCooldownEndTime().AsTime())
	assert.Equal(t, int32(1), mkt.GetTrips())
	assert.Equal(t, int64(10), mkt.GetShortWindow().GetHardBounced())
	assert.Equal(t, int64(200), mkt.GetLongWindow().GetDelivered()+mkt.GetLongWindow().GetBounced())
	if dom != "" {
		require.Len(t, out.GetBreakers(), 4)
		assert.Equal(t, corev1.BreakerScope_BREAKER_SCOPE_DOMAIN, out.GetBreakers()[3].GetScope())
		assert.Equal(t, string(dom), out.GetBreakers()[3].GetDomainId())
		assert.NotEmpty(t, out.GetBreakers()[3].GetDomainName())
	}
	assert.Equal(t, corev1.BreakerScope_BREAKER_SCOPE_VOLUME, out.GetVolume().GetScope())
	assert.Equal(t, corev1.BreakerCause_BREAKER_CAUSE_OPERATOR, out.GetVolume().GetCause())
	assert.Zero(t, out.GetVolumeLimit(), "no limit while the release exemption lasts")
	assert.InDelta(t, reputation.DefaultBounceTrip, out.GetThresholds().GetBounceTripRate(), 1e-12)
	assert.Equal(t, 5*time.Minute, out.GetThresholds().GetShortWindow().AsDuration())
	assert.Equal(t, int32(reputation.DefaultHalfOpenHourlyLimit), out.GetThresholds().GetHalfOpenHourlyLimit())
	assert.Equal(t, identEpoch, out.GetComputeTime().AsTime())

	res, err = stack.reputation.GetReputation(ctx, identAuthed(stack.adminB, &corev1.GetReputationRequest{}))
	require.NoError(t, err)
	for _, b := range res.Msg.GetBreakers() {
		assert.Equal(t, corev1.BreakerState_BREAKER_STATE_CLOSED, b.GetState(), "org A's breakers are not org B's")
	}
	assert.Equal(t, int64(reputation.DefaultAnomalyFloor), res.Msg.GetVolumeLimit())
}
