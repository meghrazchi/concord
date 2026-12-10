package nats

import (
	"context"
	"sync"
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/mailq/natstest"
)

const (
	orgID  = model.OrgID("org_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
	credID = model.CredentialID("key_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
)

// health records the onHealth calls of a subscription.
type health struct {
	mu    sync.Mutex
	calls []bool
}

func (reports *health) record(v bool) {
	reports.mu.Lock()
	defer reports.mu.Unlock()
	reports.calls = append(reports.calls, v)
}

func (reports *health) snapshot() []bool {
	reports.mu.Lock()
	defer reports.mu.Unlock()
	return append([]bool(nil), reports.calls...)
}

func newBus(t *testing.T, cfg Config) (*Bus, *natsgo.Conn) {
	t.Helper()
	conn := natstest.Connect(t, natstest.Start(t))
	bus, err := New(conn, cfg)
	require.NoError(t, err)
	return bus, conn
}

func TestNewRequiresAConnection(t *testing.T) {
	t.Parallel()
	_, err := New(nil, Config{})
	require.Error(t, err)
}

func TestConfigDefaults(t *testing.T) {
	t.Parallel()
	cfg := Config{}.withDefaults()
	assert.Equal(t, DefaultFlushTimeout, cfg.FlushTimeout)
	assert.Equal(t, DefaultPollInterval, cfg.PollInterval)
	assert.Equal(t, time.Second, Config{FlushTimeout: time.Second}.withDefaults().FlushTimeout)
}

func TestPublishReachesEverySubscriber(t *testing.T) {
	t.Parallel()
	bus, _ := newBus(t, Config{})
	received := make(chan model.CredentialInvalidation, 4)
	var reports health
	for range 2 {
		sub, err := bus.Subscribe(t.Context(), func(inv model.CredentialInvalidation) { received <- inv }, reports.record)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sub.Close()) })
	}
	assert.Equal(t, []bool{true, true}, reports.snapshot(), "each subscription reports healthy once it is confirmed")

	require.NoError(t, bus.Publish(t.Context(), model.CredentialInvalidation{OrgID: orgID, CredentialID: credID}))
	require.NoError(t, bus.Publish(t.Context(), model.CredentialInvalidation{OrgID: orgID}))

	var got []model.CredentialInvalidation
	for range 4 {
		select {
		case inv := <-received:
			got = append(got, inv)
		case <-time.After(5 * time.Second):
			t.Fatal("invalidation not delivered")
		}
	}
	assert.ElementsMatch(t, []model.CredentialInvalidation{
		{OrgID: orgID, CredentialID: credID},
		{OrgID: orgID, CredentialID: credID},
		{OrgID: orgID},
		{OrgID: orgID},
	}, got)
}

func TestPublishRejectsAnInvalidMessage(t *testing.T) {
	t.Parallel()
	bus, _ := newBus(t, Config{})
	require.ErrorIs(t, bus.Publish(t.Context(), model.CredentialInvalidation{}), model.ErrInvalid)
}

func TestMessagesCarryOnlyOpaqueIDs(t *testing.T) {
	t.Parallel()
	bus, conn := newBus(t, Config{})
	raw := make(chan []byte, 1)
	sub, err := conn.Subscribe(Subject, func(m *natsgo.Msg) { raw <- m.Data })
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	require.NoError(t, conn.Flush())

	require.NoError(t, bus.Publish(t.Context(), model.CredentialInvalidation{OrgID: orgID, CredentialID: credID}))
	select {
	case body := <-raw:
		assert.JSONEq(t, `{"org_id":"`+string(orgID)+`","credential_id":"`+string(credID)+`"}`, string(body))
	case <-time.After(5 * time.Second):
		t.Fatal("no message")
	}
}

func TestMalformedMessageReachesTheHandlerAsInvalid(t *testing.T) {
	t.Parallel()
	bus, conn := newBus(t, Config{})
	received := make(chan model.CredentialInvalidation, 1)
	sub, err := bus.Subscribe(t.Context(), func(inv model.CredentialInvalidation) { received <- inv }, func(bool) {})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sub.Close()) })

	require.NoError(t, conn.Publish(Subject, []byte("not json")))
	select {
	case inv := <-received:
		require.Error(t, inv.Validate(), "the driver never turns garbage into a valid invalidation")
	case <-time.After(5 * time.Second):
		t.Fatal("no message")
	}
}

func TestPublishAndSubscribeFailWhenTheConnectionIsClosed(t *testing.T) {
	t.Parallel()
	bus, conn := newBus(t, Config{})
	conn.Close()
	require.ErrorIs(t, bus.Publish(t.Context(), model.CredentialInvalidation{OrgID: orgID}), model.ErrUnavailable)
	_, err := bus.Subscribe(t.Context(), func(model.CredentialInvalidation) {}, func(bool) {})
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestFlushFailureIsUnavailable(t *testing.T) {
	t.Parallel()
	bus, conn := newBus(t, Config{})
	ctx, cancel := context.WithTimeout(t.Context(), time.Nanosecond)
	defer cancel()
	// A deadline that has passed leaves a one millisecond budget; closing the
	// connection mid-flush makes the round trip fail.
	conn.Close()
	require.ErrorIs(t, bus.Publish(ctx, model.CredentialInvalidation{OrgID: orgID}), model.ErrUnavailable)
}

func TestFlushBudgetFollowsTheContextDeadline(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 5*time.Second, flushBudget(t.Context(), 5*time.Second))
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	assert.Less(t, flushBudget(ctx, 5*time.Second), 5*time.Second+1)
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelExpired()
	assert.Equal(t, time.Millisecond, flushBudget(expired, 5*time.Second))
}

func TestClosingTheConnectionReportsUnhealthy(t *testing.T) {
	t.Parallel()
	bus, conn := newBus(t, Config{PollInterval: 5 * time.Millisecond})
	var reports health
	sub, err := bus.Subscribe(t.Context(), func(model.CredentialInvalidation) {}, reports.record)
	require.NoError(t, err)

	conn.Close()
	require.Eventually(t, func() bool { return len(reports.snapshot()) == 2 }, 5*time.Second, time.Millisecond)
	assert.Equal(t, []bool{true, false}, reports.snapshot())
	time.Sleep(30 * time.Millisecond)
	assert.Len(t, reports.snapshot(), 2, "an unhealthy subscription is reported once")
	require.NoError(t, sub.Close(), "closing after the connection is gone is not an error")
	require.NoError(t, sub.Close(), "and Close is idempotent")
}

func TestDroppedMessagesAndReconnectsAreReportedAsAGap(t *testing.T) {
	t.Parallel()
	bus, conn := newBus(t, Config{PollInterval: time.Hour}) // the test drives check itself
	var reports health
	block := make(chan struct{})
	closer, err := bus.Subscribe(t.Context(), func(model.CredentialInvalidation) { <-block }, reports.record)
	require.NoError(t, err)
	watch, ok := closer.(*watcher)
	require.True(t, ok)
	t.Cleanup(func() {
		close(block)
		require.NoError(t, closer.Close())
	})

	watch.check()
	assert.Equal(t, []bool{true}, reports.snapshot(), "nothing happened")

	// A reconnect since the last check: messages in between were lost.
	watch.reconnects--
	watch.check()
	assert.Equal(t, []bool{true, false, true}, reports.snapshot())

	// A slow consumer drops messages.
	require.NoError(t, watch.sub.SetPendingLimits(1, 1<<20))
	for range 20 {
		require.NoError(t, bus.Publish(t.Context(), model.CredentialInvalidation{OrgID: orgID}))
	}
	require.Eventually(t, func() bool { d, _ := watch.sub.Dropped(); return d > 0 }, 5*time.Second, time.Millisecond)
	watch.check()
	assert.Equal(t, []bool{true, false, true, false, true}, reports.snapshot())
	assert.True(t, conn.IsConnected())
}

func TestRecoversWhenTheSubscriptionIsValidAgain(t *testing.T) {
	t.Parallel()
	bus, _ := newBus(t, Config{PollInterval: time.Hour})
	var reports health
	closer, err := bus.Subscribe(t.Context(), func(model.CredentialInvalidation) {}, reports.record)
	require.NoError(t, err)
	watch, ok := closer.(*watcher)
	require.True(t, ok)
	t.Cleanup(func() { require.NoError(t, closer.Close()) })

	watch.healthy = false // as if an earlier check saw the connection down
	watch.check()
	assert.Equal(t, []bool{true, true}, reports.snapshot(), "back up: reported healthy without a spurious unhealthy")
}
