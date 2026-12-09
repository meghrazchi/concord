package worker_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/mailq"
	"github.com/meghrazchi/concord/internal/worker"
)

// deadLetter stores a DLQ entry as the worker does.
func (e *env) deadLetter(t *testing.T, lane mailq.Lane, org, id, reason string) {
	t.Helper()
	m := nats.NewMsg(mailq.DLQSubject(lane, org))
	if id != "" {
		m.Data = e.entry(t, lane, org, id).Data
	} else {
		m.Data = []byte("garbage")
	}
	m.Header.Set("Concord-Dlq-Reason", reason)
	_, err := e.js.PublishMsg(t.Context(), m)
	require.NoError(t, err)
}

func TestReplayDLQ(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	env.deadLetter(t, mailq.LaneTx, orgA, msgID(1), worker.ReasonExhausted)
	env.deadLetter(t, mailq.LaneMkt, orgB, msgID(2), worker.ReasonExhausted)
	env.deadLetter(t, mailq.LaneTx, orgA, msgID(3), worker.ReasonRejected)
	env.deadLetter(t, mailq.LaneTx, orgA, "", worker.ReasonRejected) // malformed

	dry, err := worker.ReplayDLQ(t.Context(), env.js, worker.ReplayOptions{Reason: worker.ReasonExhausted, DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, worker.ReplayResult{Replayed: 2, Skipped: 2}, dry)
	assert.Len(t, env.dlq(t), 4, "a dry run changes nothing")

	res, err := worker.ReplayDLQ(t.Context(), env.js, worker.ReplayOptions{Lane: mailq.LaneTx, Reason: worker.ReasonExhausted})
	require.NoError(t, err)
	assert.Equal(t, worker.ReplayResult{Replayed: 1, Skipped: 2}, res)
	assert.Equal(t, uint64(1), env.pending(t, mailq.StreamTx))
	assert.Equal(t, uint64(0), env.pending(t, mailq.StreamMkt))
	assert.ElementsMatch(t, []string{"exhausted", "rejected", "rejected"}, env.dlq(t))

	// Replayed entries start over and are delivered.
	env.start(t, testConfig())
	require.Eventually(t, func() bool { return env.pending(t, mailq.StreamTx) == 0 }, wait, tick)
	calls := env.core.callsFor(msgID(1))
	require.Len(t, calls, 1)
	assert.Equal(t, uint32(1), calls[0].attempt)

	// The limit, and "any" reason, still skip the malformed entry.
	res, err = worker.ReplayDLQ(t.Context(), env.js, worker.ReplayOptions{Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Replayed)
	res, err = worker.ReplayDLQ(t.Context(), env.js, worker.ReplayOptions{})
	require.NoError(t, err)
	assert.Equal(t, worker.ReplayResult{Replayed: 1, Skipped: 1}, res)
	assert.Equal(t, []string{"rejected"}, env.dlq(t))

	_, err = worker.ReplayDLQ(t.Context(), env.js, worker.ReplayOptions{Lane: "bogus"})
	require.Error(t, err)
}

// TestExhaustedEntryReplaysEndToEnd: an entry dead-lettered while the core
// was down is delivered after a replay.
func TestExhaustedEntryReplaysEndToEnd(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	var down atomic.Bool
	down.Store(true)
	env.core.respond = func(context.Context, call) (*corev1.DeliverMessageResponse, error) {
		if down.Load() {
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("down"))
		}
		return &corev1.DeliverMessageResponse{}, nil
	}
	w := env.start(t, testConfig())
	env.publish(t, mailq.LaneTx, orgA, msgID(1))
	require.Eventually(t, func() bool { return len(env.dlq(t)) == 1 }, wait, tick)
	require.NoError(t, w.Shutdown(t.Context()))
	down.Store(false)
	res, err := worker.ReplayDLQ(t.Context(), env.js, worker.ReplayOptions{Reason: worker.ReasonExhausted})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Replayed)
	env.start(t, testConfig())
	require.Eventually(t, func() bool { return env.pending(t, mailq.StreamTx) == 0 }, wait, tick)
	assert.Empty(t, env.dlq(t))
}

func TestRunCommand(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	env.deadLetter(t, mailq.LaneMkt, orgA, msgID(1), worker.ReasonExhausted)
	cfg := testConfig()
	cfg.NATSURL = env.srv.ClientURL()
	run := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := worker.RunCommand(t.Context(), &cfg, args, &out, io.Discard)
		return code, out.String()
	}
	code, out := run("dlq-replay", "-lane", "mkt", "-dry-run")
	assert.Equal(t, 0, code)
	assert.Equal(t, "replayed 1, skipped 0\n", out)
	code, out = run("dlq-replay", "-reason", "any")
	assert.Equal(t, 0, code)
	assert.Equal(t, "replayed 1, skipped 0\n", out)
	assert.Equal(t, uint64(1), env.pending(t, mailq.StreamMkt))

	for _, args := range [][]string{
		{"dlq-replay", "-lane", "x"},
		{"dlq-replay", "-reason", "x"},
		{"dlq-replay", "-limit", "-1"},
		{"dlq-replay", "extra"},
		{"dlq-replay", "-nope"},
		{"bogus"},
	} {
		code, _ := run(args...)
		assert.Equal(t, 2, code, args)
	}
	code, out = run("help")
	assert.Equal(t, 0, code)
	assert.Contains(t, out, "dlq-replay")

	bad := cfg
	bad.NATSURL = "nats://127.0.0.1:1"
	var errb bytes.Buffer
	assert.Equal(t, 1, worker.RunCommand(t.Context(), &bad, []string{"dlq-replay"}, &bytes.Buffer{}, &errb))
}
