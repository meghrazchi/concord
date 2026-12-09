package worker_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/mailq"
	"github.com/meghrazchi/concord/internal/platform/mailq/natstest"
	"github.com/meghrazchi/concord/internal/worker"
)

func TestDeliversAndAcknowledges(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	w := env.start(t, testConfig())
	require.NoError(t, w.Ready(t.Context()))
	env.publish(t, mailq.LaneTx, orgA, msgID(1))
	env.publish(t, mailq.LaneMkt, orgB, msgID(2))
	require.Eventually(t, func() bool {
		return env.pending(t, mailq.StreamTx) == 0 && env.pending(t, mailq.StreamMkt) == 0
	}, wait, tick)
	calls := env.core.snapshot()
	require.Len(t, calls, 2)
	for _, c := range calls {
		assert.Equal(t, uint32(1), c.attempt)
		assert.False(t, c.final)
	}
	assert.Empty(t, env.dlq(t))
}

func TestDuplicatePublishDeliversOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.publish(t, mailq.LaneTx, orgA, msgID(1))
	e.publish(t, mailq.LaneTx, orgA, msgID(1)) // outbox replay inside the window
	e.start(t, testConfig())
	require.Eventually(t, func() bool { return e.pending(t, mailq.StreamTx) == 0 }, wait, tick)
	assert.Len(t, e.core.callsFor(msgID(1)), 1)
}

func TestRetryRedeliversWithBackoff(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	env.core.respond = func(_ context.Context, c call) (*corev1.DeliverMessageResponse, error) {
		if c.attempt == 1 {
			return &corev1.DeliverMessageResponse{Outcomes: &corev1.RecipientOutcomes{Deferred: 1}, Retry: true}, nil
		}
		return &corev1.DeliverMessageResponse{Outcomes: &corev1.RecipientOutcomes{Sent: 1}}, nil
	}
	env.start(t, testConfig())
	env.publish(t, mailq.LaneTx, orgA, msgID(1))
	require.Eventually(t, func() bool { return len(env.core.callsFor(msgID(1))) == 2 }, wait, tick)
	require.Eventually(t, func() bool { return env.pending(t, mailq.StreamTx) == 0 }, wait, tick)
	calls := env.core.callsFor(msgID(1))
	assert.Equal(t, []uint32{1, 2}, []uint32{calls[0].attempt, calls[1].attempt})
	assert.GreaterOrEqual(t, calls[1].at.Sub(calls[0].at), 20*time.Millisecond, "redelivered after the backoff") // timing: a lower bound, which load cannot break
}

func TestFinalAttemptLetsTheCoreGiveUp(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	env.core.respond = func(_ context.Context, c call) (*corev1.DeliverMessageResponse, error) {
		if c.final {
			return &corev1.DeliverMessageResponse{Outcomes: &corev1.RecipientOutcomes{Bounced: 1}, GaveUp: true}, nil
		}
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("relay down"))
	}
	env.start(t, testConfig())
	env.publish(t, mailq.LaneMkt, orgA, msgID(1))
	require.Eventually(t, func() bool { return env.pending(t, mailq.StreamMkt) == 0 }, wait, tick)
	calls := env.core.callsFor(msgID(1))
	require.Len(t, calls, 4)
	assert.True(t, calls[3].final)
	assert.False(t, calls[2].final)
	assert.Empty(t, env.dlq(t), "the core gave up: nothing to dead-letter")
}

func TestDeadLetters(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		respond func(context.Context, call) (*corev1.DeliverMessageResponse, error)
		calls   int
		reason  string
	}{
		"exhausted": {func(context.Context, call) (*corev1.DeliverMessageResponse, error) {
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("down"))
		}, 6, "exhausted"},
		"rejected": {func(context.Context, call) (*corev1.DeliverMessageResponse, error) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("bad id"))
		}, 1, "rejected"},
		"retry on final": {respondWith(&corev1.DeliverMessageResponse{Retry: true}), 6, "exhausted"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.core.respond = tc.respond
			e.start(t, testConfig())
			e.publish(t, mailq.LaneTx, orgA, msgID(1))
			require.Eventually(t, func() bool { return len(e.dlq(t)) == 1 }, wait, tick)
			assert.Equal(t, []string{tc.reason}, e.dlq(t))
			require.Eventually(t, func() bool { return e.pending(t, mailq.StreamTx) == 0 }, wait, tick)
			assert.Len(t, e.core.callsFor(msgID(1)), tc.calls)
		})
	}
}

func TestMalformedEntriesAreDeadLettered(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	env.start(t, testConfig())
	// Body org differs from the subject org.
	m := env.entry(t, mailq.LaneTx, orgB, msgID(1))
	m.Subject = "tx.instant." + orgA
	_, err := env.js.PublishMsg(t.Context(), m)
	require.NoError(t, err)
	// Not JSON at all.
	_, err = env.js.Publish(t.Context(), "tx.instant."+orgA, []byte("garbage"))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(env.dlq(t)) == 2 }, wait, tick)
	assert.Equal(t, []string{"rejected", "rejected"}, env.dlq(t))
	assert.Empty(t, env.core.snapshot(), "the core is never called for a malformed entry")
}

// TestTransactionalNotDelayedByMarketingBacklog is the fairness bound: an
// organization with 1000 queued marketing entries does not delay another
// organization's transactional entry beyond a bound.
func TestTransactionalNotDelayedByMarketingBacklog(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	env.core.respond = func(ctx context.Context, _ call) (*corev1.DeliverMessageResponse, error) {
		select { // each delivery takes a while
		case <-time.After(5 * time.Millisecond):
		case <-ctx.Done():
		}
		return &corev1.DeliverMessageResponse{Outcomes: &corev1.RecipientOutcomes{Sent: 1}}, nil
	}
	env.publishMany(t, mailq.LaneMkt, orgA, 1000, 1000)
	env.start(t, testConfig())
	require.Eventually(t, func() bool { return len(env.core.snapshot()) >= 20 }, wait, tick, "the marketing backlog is being worked")

	published := time.Now()
	env.publish(t, mailq.LaneTx, orgB, msgID(1))
	require.Eventually(t, func() bool { return len(env.core.callsFor(msgID(1))) == 1 }, wait, time.Millisecond)
	latency := env.core.callsFor(msgID(1))[0].at.Sub(published)
	t.Logf("transactional latency %s with %d marketing entries still queued", latency, env.pending(t, mailq.StreamMkt))
	assert.Less(t, latency, 500*time.Millisecond, "transactional latency under a marketing backlog") // timing: waiting, not CPU; a delayed lane waits for the 1000-entry backlog (seconds)
	assert.Positive(t, env.pending(t, mailq.StreamMkt), "the backlog was still queued: the bound did not come from draining it")
}

// TestMarketingRoundRobinAcrossOrganizations: a small sender is served
// while another organization's large backlog is still queued.
func TestMarketingRoundRobinAcrossOrganizations(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	env.core.respond = func(ctx context.Context, _ call) (*corev1.DeliverMessageResponse, error) {
		select {
		case <-time.After(2 * time.Millisecond):
		case <-ctx.Done():
		}
		return &corev1.DeliverMessageResponse{Outcomes: &corev1.RecipientOutcomes{Sent: 1}}, nil
	}
	env.publishMany(t, mailq.LaneMkt, orgA, 1000, 1000)
	env.publish(t, mailq.LaneMkt, orgB, msgID(1))
	env.start(t, testConfig())
	require.Eventually(t, func() bool { return len(env.core.callsFor(msgID(1))) == 1 }, wait, time.Millisecond)
	before := 0
	for _, c := range env.core.snapshot() {
		if c.msg == msgID(1) {
			break
		}
		before++
	}
	t.Logf("organization B served after %d deliveries of A", before)
	assert.Less(t, before, 50, "organization B waited behind at most a few rounds of A")
	// Organization A never held more than its share of slots at once.
	assert.Positive(t, env.pending(t, mailq.StreamMkt))
}

func TestShutdownDrainsInFlight(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	env.core.respond = func(context.Context, call) (*corev1.DeliverMessageResponse, error) {
		started <- struct{}{}
		<-release
		return &corev1.DeliverMessageResponse{}, nil
	}
	w := env.start(t, testConfig())
	env.publish(t, mailq.LaneTx, orgA, msgID(1))
	<-started
	done := make(chan error, 1)
	go func() { done <- w.Shutdown(t.Context()) }()
	time.Sleep(20 * time.Millisecond) // let Shutdown reach the wait
	close(release)
	require.NoError(t, <-done)
	assert.Equal(t, uint64(0), env.pending(t, mailq.StreamTx), "the in-flight delivery was acknowledged")
	require.Error(t, w.Ready(t.Context()), "the connection is drained")
}

func TestShutdownBudgetInterruptsAndRedelivers(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	started := make(chan struct{}, 1)
	env.core.respond = func(ctx context.Context, _ call) (*corev1.DeliverMessageResponse, error) {
		started <- struct{}{}
		<-ctx.Done()
		return nil, connect.NewError(connect.CodeCanceled, ctx.Err())
	}
	w := env.start(t, testConfig())
	env.publish(t, mailq.LaneTx, orgA, msgID(1))
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_ = w.Shutdown(ctx)
	assert.Equal(t, uint64(1), env.pending(t, mailq.StreamTx), "the interrupted entry stays queued")
	assert.Empty(t, env.dlq(t))

	// Another worker picks it up right away (Nak without delay).
	env.core.respond = nil
	env.start(t, testConfig())
	require.Eventually(t, func() bool { return env.pending(t, mailq.StreamTx) == 0 }, wait, tick)
}

func TestSingleLaneWorker(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cfg := testConfig()
	cfg.Lanes = []string{"mkt"}
	e.start(t, cfg)
	e.publish(t, mailq.LaneTx, orgA, msgID(1))
	e.publish(t, mailq.LaneMkt, orgA, msgID(2))
	require.Eventually(t, func() bool { return len(e.core.callsFor(msgID(2))) == 1 }, wait, tick)
	assert.Empty(t, e.core.callsFor(msgID(1)), "the transactional lane is not consumed")
	assert.Equal(t, uint64(1), e.pending(t, mailq.StreamTx))
}

func TestNewAndStartErrors(t *testing.T) {
	t.Parallel()
	s := natstest.Start(t)
	conn := natstest.Connect(t, s)
	log := slog.New(slog.DiscardHandler)
	_, err := worker.New(worker.Options{Core: &fakeCore{}, Config: testConfig(), Logger: log})
	require.Error(t, err)
	bad := testConfig()
	bad.OrgInFlight = 0
	_, err = worker.New(worker.Options{Conn: conn, Core: &fakeCore{}, Config: bad, Logger: log})
	require.Error(t, err)
	none := testConfig()
	none.Lanes = nil
	_, err = worker.New(worker.Options{Conn: conn, Core: &fakeCore{}, Config: none, Logger: log})
	require.Error(t, err)

	w, err := worker.New(worker.Options{Conn: conn, Core: &fakeCore{}, Config: testConfig(), Logger: log})
	require.NoError(t, err)
	require.NoError(t, w.Start(t.Context()))
	require.Error(t, w.Start(t.Context()), "started twice")
	require.NoError(t, w.Shutdown(t.Context()))
}

// TestConsumerRecreatedAfterRemoval: a consumer removed on the server (for
// example by its inactive threshold) is created again on the next round.
func TestConsumerRecreatedAfterRemoval(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.start(t, testConfig())
	e.publish(t, mailq.LaneTx, orgA, msgID(1))
	require.Eventually(t, func() bool { return e.pending(t, mailq.StreamTx) == 0 }, wait, tick)
	require.NoError(t, e.js.DeleteConsumer(t.Context(), mailq.StreamTx, "worker_tx_"+orgA))
	e.publish(t, mailq.LaneTx, orgA, msgID(2))
	require.Eventually(t, func() bool { return e.pending(t, mailq.StreamTx) == 0 }, wait, tick)
	assert.Len(t, e.core.callsFor(msgID(2)), 1)
}

// TestAckPendingCapHoldsAnOrganization: with every unacknowledged slot of
// an organization taken by delayed redeliveries, its next entry waits while
// other organizations keep flowing.
func TestAckPendingCapHoldsAnOrganization(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	cfg := testConfig()
	cfg.OrgInFlight, cfg.OrgMaxAckPending = 1, 1
	cfg.BackoffMin, cfg.BackoffMax = 300*time.Millisecond, 300*time.Millisecond
	env.core.respond = func(_ context.Context, c call) (*corev1.DeliverMessageResponse, error) {
		if c.msg == msgID(1) && c.attempt == 1 {
			return &corev1.DeliverMessageResponse{Retry: true}, nil
		}
		return &corev1.DeliverMessageResponse{}, nil
	}
	env.start(t, cfg)
	env.publish(t, mailq.LaneMkt, orgA, msgID(1))
	require.Eventually(t, func() bool { return len(env.core.callsFor(msgID(1))) == 1 }, wait, tick)
	env.publish(t, mailq.LaneMkt, orgA, msgID(2))
	env.publish(t, mailq.LaneMkt, orgB, msgID(3))
	require.Eventually(t, func() bool { return len(env.core.callsFor(msgID(3))) == 1 }, wait, tick)
	require.Eventually(t, func() bool { return env.pending(t, mailq.StreamMkt) == 0 }, wait, tick)
	assert.Len(t, env.core.callsFor(msgID(1)), 2)
	assert.Len(t, env.core.callsFor(msgID(2)), 1)
}

// TestInterruptedFinalAttemptIsRetried is the regression for a final
// attempt cut short (rolling deploy, eviction): the server's max
// deliveries used to strand the entry, neither redelivered nor
// dead-lettered, with its recipients pending forever.
func TestInterruptedFinalAttemptIsRetried(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	cfg := testConfig()
	cfg.MaxDeliver = 1
	started := make(chan struct{}, 1)
	env.core.respond = func(ctx context.Context, c call) (*corev1.DeliverMessageResponse, error) {
		if c.attempt == 1 {
			started <- struct{}{}
			<-ctx.Done()
			return nil, connect.NewError(connect.CodeCanceled, ctx.Err())
		}
		return &corev1.DeliverMessageResponse{Outcomes: &corev1.RecipientOutcomes{Bounced: 1}, GaveUp: true}, nil
	}
	w := env.start(t, cfg)
	env.publish(t, mailq.LaneTx, orgA, msgID(1))
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_ = w.Shutdown(ctx)

	env.start(t, cfg)
	require.Eventually(t, func() bool { return env.pending(t, mailq.StreamTx) == 0 }, wait, tick)
	calls := env.core.callsFor(msgID(1))
	require.Len(t, calls, 2)
	assert.True(t, calls[1].final, "retried as a final attempt")
	assert.Equal(t, uint32(2), calls[1].attempt)
	assert.Empty(t, env.dlq(t), "the core gave up on the retry")
}

// TestInterruptedLastAttemptIsDeadLettered: when even the last attempt ends
// without an outcome, the entry is dead-lettered on its next delivery
// instead of aging out of the stream unnoticed.
func TestInterruptedLastAttemptIsDeadLettered(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	cfg := testConfig()
	cfg.MaxDeliver, cfg.FinalRetries = 1, 0
	started := make(chan struct{}, 1)
	env.core.respond = func(ctx context.Context, _ call) (*corev1.DeliverMessageResponse, error) {
		started <- struct{}{}
		<-ctx.Done()
		return nil, connect.NewError(connect.CodeCanceled, ctx.Err())
	}
	w := env.start(t, cfg)
	env.publish(t, mailq.LaneTx, orgA, msgID(1))
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_ = w.Shutdown(ctx)

	env.start(t, cfg)
	require.Eventually(t, func() bool { return len(env.dlq(t)) == 1 }, wait, tick)
	assert.Equal(t, []string{"exhausted"}, env.dlq(t))
	require.Eventually(t, func() bool { return env.pending(t, mailq.StreamTx) == 0 }, wait, tick)
	assert.Len(t, env.core.callsFor(msgID(1)), 1, "the core is not called past the last attempt")
}

// TestFailedFinalAttemptIsRetriedUntilTheCoreGivesUp is the regression for
// a final attempt that failed in transit (core or database down, wrong
// token): it used to be dead-lettered although the core never bounced the
// pending recipients.
func TestFailedFinalAttemptIsRetriedUntilTheCoreGivesUp(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	env.core.respond = func(_ context.Context, c call) (*corev1.DeliverMessageResponse, error) {
		if c.attempt < 5 {
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("core down"))
		}
		return &corev1.DeliverMessageResponse{Outcomes: &corev1.RecipientOutcomes{Bounced: 1}, GaveUp: true}, nil
	}
	env.start(t, testConfig()) // MaxDeliver 4, FinalRetries 2
	env.publish(t, mailq.LaneTx, orgA, msgID(1))
	require.Eventually(t, func() bool { return env.pending(t, mailq.StreamTx) == 0 }, wait, tick)
	calls := env.core.callsFor(msgID(1))
	require.Len(t, calls, 5)
	assert.True(t, calls[3].final)
	assert.True(t, calls[4].final)
	assert.Empty(t, env.dlq(t))
}

// TestAckPendingCapKeepsTheConsumer is the regression for an organization
// at its ack-pending cap: every round used to recreate its consumer (a
// JetStream API write) and stall the lane meanwhile.
func TestAckPendingCapKeepsTheConsumer(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	var mu sync.Mutex
	creates := 0
	sub, err := env.nc.Subscribe("$JS.API.CONSUMER.>", func(m *nats.Msg) {
		if strings.Contains(m.Subject, "CREATE") && strings.Contains(m.Subject, "worker_mkt_"+orgA) {
			mu.Lock()
			creates++
			mu.Unlock()
		}
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	cfg := testConfig()
	cfg.OrgInFlight, cfg.OrgMaxAckPending = 1, 1
	cfg.BackoffMin, cfg.BackoffMax = 1500*time.Millisecond, 1500*time.Millisecond
	env.core.respond = func(_ context.Context, c call) (*corev1.DeliverMessageResponse, error) {
		if c.msg == msgID(1) && c.attempt == 1 {
			return &corev1.DeliverMessageResponse{Retry: true}, nil
		}
		return &corev1.DeliverMessageResponse{}, nil
	}
	env.start(t, cfg)
	env.publish(t, mailq.LaneMkt, orgA, msgID(1))
	require.Eventually(t, func() bool { return len(env.core.callsFor(msgID(1))) == 1 }, wait, tick)
	env.publish(t, mailq.LaneMkt, orgA, msgID(2)) // waits behind the cap
	require.Eventually(t, func() bool { return env.pending(t, mailq.StreamMkt) == 0 }, wait, tick)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, creates, "the consumer is created once, not on every capped round")
}

// TestCappedOrganizationDoesNotStallTheLane is the regression for a pull of
// an organization at its ack-pending cap: the server holds such a no-wait
// pull open (up to a second), and the round used to wait for it before
// serving any other organization, transactional ones included.
func TestCappedOrganizationDoesNotStallTheLane(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	cfg := testConfig()
	cfg.OrgInFlight, cfg.OrgMaxAckPending = 1, 1
	cfg.BackoffMin, cfg.BackoffMax = 5*time.Second, 5*time.Second
	cfg.TxDiscoverInterval = time.Minute // only the doorbell wakes the lane
	env.core.respond = func(_ context.Context, c call) (*corev1.DeliverMessageResponse, error) {
		if c.msg == msgID(1) {
			return &corev1.DeliverMessageResponse{Retry: true}, nil
		}
		return &corev1.DeliverMessageResponse{}, nil
	}
	env.start(t, cfg)
	env.publish(t, mailq.LaneTx, orgA, msgID(1))
	require.Eventually(t, func() bool { return len(env.core.callsFor(msgID(1))) == 1 }, wait, tick)
	for i := 2; i <= 4; i++ {
		env.publish(t, mailq.LaneTx, orgA, msgID(i)) // each wakes the lane; A stays capped
		time.Sleep(50 * time.Millisecond)
	}
	published := time.Now()
	env.publish(t, mailq.LaneTx, orgB, msgID(10))
	require.Eventually(t, func() bool { return len(env.core.callsFor(msgID(10))) == 1 }, wait, time.Millisecond)
	latency := env.core.callsFor(msgID(10))[0].at.Sub(published)
	assert.Less(t, latency, 300*time.Millisecond, "organization B waited behind A's capped pull") // timing: waiting, not CPU; the regression held the lane for the server's one-second pull
}

// TestDeadLetterFailureKeepsTheEntry: an entry is terminated only once its
// copy is in CONCORD_DLQ, so a DLQ outage never loses it.
func TestDeadLetterFailureKeepsTheEntry(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	require.NoError(t, env.js.DeleteStream(t.Context(), mailq.StreamDLQ))
	cfg := testConfig()
	cfg.BackoffMin = 50 * time.Millisecond
	env.start(t, cfg)
	_, err := env.js.Publish(t.Context(), "tx.instant."+orgA, []byte("garbage"))
	require.NoError(t, err)
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, uint64(1), env.pending(t, mailq.StreamTx), "kept while the DLQ is unavailable")
	require.NoError(t, mailq.Provision(t.Context(), env.js, mailq.StreamConfig{Replicas: 1, Storage: mailq.StorageMemory}))
	require.Eventually(t, func() bool { return len(env.dlq(t)) == 1 }, wait, tick)
	require.Eventually(t, func() bool { return env.pending(t, mailq.StreamTx) == 0 }, wait, tick)
}
