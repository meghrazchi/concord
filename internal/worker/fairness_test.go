package worker_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/mailq"
	"github.com/meghrazchi/concord/internal/platform/testtiming"
)

const (
	// campaignBacklog is a 100k-contact campaign fanned out into the
	// marketing lane of one organization.
	campaignBacklog = 100_000
	// transactionalBurst is another organization's transactional traffic
	// while that backlog is queued.
	transactionalBurst = 500
	// transactionalP99Budget is the Phase 5 and Phase 6 exit bound: a
	// marketing backlog must not push transactional p99 past one second.
	transactionalP99Budget = time.Second
	publishChunk           = 2_000
)

// TestCampaignBacklogHoldsTheTransactionalSLO is the Phase 6 fairness exit:
// organization A has 100k marketing entries queued (what a campaign fan-out
// to 100k contacts produces) and organization B sends 500 transactional
// messages. B's p99 enqueue-to-delivery latency stays under one second while
// A's backlog is still queued, and B is never starved of its own marketing
// share either (covered by TestMarketingRoundRobinAcrossOrganizations).
//
// The one-second bound holds as measured without the race detector; under
// -race it widens by testtiming.RaceFactor, which still fails a lane that
// queues transactional mail behind the backlog (that takes minutes).
func TestCampaignBacklogHoldsTheTransactionalSLO(t *testing.T) {
	t.Parallel()
	testtiming.Budget(t)
	env := newEnv(t)
	var mu sync.Mutex
	deliveredAt := map[string]time.Time{}
	env.core.respond = func(ctx context.Context, delivery call) (*corev1.DeliverMessageResponse, error) {
		work := 5 * time.Millisecond // a marketing delivery
		if delivery.org == orgB {
			work = time.Millisecond
			mu.Lock()
			deliveredAt[delivery.msg] = delivery.at
			mu.Unlock()
		}
		select {
		case <-time.After(work):
		case <-ctx.Done():
		}
		return &corev1.DeliverMessageResponse{Outcomes: &corev1.RecipientOutcomes{Sent: 1}}, nil
	}
	for from := 0; from < campaignBacklog; from += publishChunk {
		env.publishMany(t, mailq.LaneMkt, orgA, from, publishChunk)
	}
	env.start(t, testConfig())
	require.Eventually(t, func() bool { return len(env.core.snapshot()) >= 20 }, wait, tick, "the campaign backlog is being worked")

	publishedAt := map[string]time.Time{}
	for n := range transactionalBurst {
		id := msgID(campaignBacklog + n)
		publishedAt[id] = time.Now()
		env.publish(t, mailq.LaneTx, orgB, id)
	}
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(deliveredAt) >= transactionalBurst
	}, 30*time.Second, 10*time.Millisecond, "every transactional message is delivered")

	mu.Lock()
	latencies := make([]time.Duration, 0, transactionalBurst)
	for id, at := range deliveredAt {
		latencies = append(latencies, at.Sub(publishedAt[id]))
	}
	mu.Unlock()
	slices.Sort(latencies)
	p99 := latencies[len(latencies)*99/100]
	t.Logf("transactional p50 %s p99 %s max %s with %d marketing entries still queued",
		latencies[len(latencies)/2], p99, latencies[len(latencies)-1], env.pending(t, mailq.StreamMkt))
	assert.Less(t, p99, testtiming.Scale(transactionalP99Budget), "transactional p99 under a 100k marketing backlog")
	assert.Greater(t, env.pending(t, mailq.StreamMkt), uint64(campaignBacklog/2),
		"most of the backlog was still queued: the bound did not come from draining it")
}
