package worker_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/mailq"
	"github.com/meghrazchi/concord/internal/platform/mailq/natstest"
	"github.com/meghrazchi/concord/internal/worker"
)

const (
	orgA = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	orgB = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2B"
)

// call is one DeliverMessage request seen by the fake core.
type call struct {
	org, msg string
	attempt  uint32
	final    bool
	at       time.Time
}

// fakeCore answers DeliverMessage with respond (default: done).
type fakeCore struct {
	mu      sync.Mutex
	calls   []call
	respond func(ctx context.Context, c call) (*corev1.DeliverMessageResponse, error)
}

func (f *fakeCore) DeliverMessage(ctx context.Context, req *connect.Request[corev1.DeliverMessageRequest]) (*connect.Response[corev1.DeliverMessageResponse], error) {
	c := call{org: req.Msg.GetOrgId(), msg: req.Msg.GetMessageId(), attempt: req.Msg.GetAttempt(), final: req.Msg.GetFinalAttempt(), at: time.Now()}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	respond := f.respond
	f.mu.Unlock()
	if respond == nil {
		return connect.NewResponse(&corev1.DeliverMessageResponse{Outcomes: &corev1.RecipientOutcomes{Sent: 1}}), nil
	}
	resp, err := respond(ctx, c)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (f *fakeCore) snapshot() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]call(nil), f.calls...)
}

// callsFor returns the calls for one message.
func (f *fakeCore) callsFor(msg string) []call {
	var out []call
	for _, c := range f.snapshot() {
		if c.msg == msg {
			out = append(out, c)
		}
	}
	return out
}

type env struct {
	srv  *server.Server
	nc   *nats.Conn // the test's own connection
	js   jetstream.JetStream
	core *fakeCore
}

func newEnv(t *testing.T) *env {
	t.Helper()
	s := natstest.Start(t)
	nc := natstest.Connect(t, s)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	require.NoError(t, mailq.Provision(t.Context(), js, mailq.StreamConfig{Replicas: 1, Storage: mailq.StorageMemory}))
	return &env{srv: s, nc: nc, js: js, core: &fakeCore{}}
}

func testConfig() worker.Config {
	return worker.Config{
		Lanes: []string{"tx", "mkt"}, TxConcurrency: 8, MktConcurrency: 4, OrgInFlight: 2, OrgMaxAckPending: 1000,
		MaxDeliver: 4, FinalRetries: 2, CallTimeout: 5 * time.Second, BackoffMin: 20 * time.Millisecond, BackoffMax: 100 * time.Millisecond,
		TxDiscoverInterval: 20 * time.Millisecond, MktDiscoverInterval: 20 * time.Millisecond,
		ConsumerInactiveThreshold: time.Minute,
	}
}

// start runs a worker over its own connection; it is shut down when the
// test ends (unless the test shut it down).
func (e *env) start(t *testing.T, cfg worker.Config) *worker.Worker {
	t.Helper()
	nc, err := nats.Connect(e.srv.ClientURL())
	require.NoError(t, err)
	w, err := worker.New(worker.Options{Conn: nc, Core: e.core, Config: cfg, Logger: slog.New(slog.DiscardHandler)})
	require.NoError(t, err)
	require.NoError(t, w.Start(t.Context()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = w.Shutdown(ctx)
	})
	return w
}

func msgID(n int) string { return fmt.Sprintf("msg_%026d", n) }

// publish enqueues one entry as the core does.
func (e *env) publish(t *testing.T, lane mailq.Lane, org, id string) {
	t.Helper()
	m := e.entry(t, lane, org, id)
	_, err := e.js.PublishMsg(t.Context(), m, jetstream.WithMsgID(id))
	require.NoError(t, err)
}

func (e *env) entry(t *testing.T, lane mailq.Lane, org, id string) *nats.Msg {
	t.Helper()
	subject, err := mailq.Subject(lane, org)
	require.NoError(t, err)
	body, err := mailq.Envelope{OrgID: org, MessageID: id, Lane: lane}.Marshal()
	require.NoError(t, err)
	m := nats.NewMsg(subject)
	m.Data = body
	return m
}

// publishMany enqueues n entries asynchronously.
func (e *env) publishMany(t *testing.T, lane mailq.Lane, org string, from, n int) {
	t.Helper()
	for i := range n {
		id := msgID(from + i)
		_, err := e.js.PublishMsgAsync(e.entry(t, lane, org, id), jetstream.WithMsgID(id))
		require.NoError(t, err)
	}
	select {
	case <-e.js.PublishAsyncComplete():
	case <-time.After(10 * time.Second):
		t.Fatal("async publishes not acknowledged")
	}
}

// pending returns the entries left in a stream.
func (e *env) pending(t *testing.T, stream string) uint64 {
	t.Helper()
	s, err := e.js.Stream(t.Context(), stream)
	require.NoError(t, err)
	info, err := s.Info(t.Context())
	require.NoError(t, err)
	return info.State.Msgs
}

// dlq returns the dead-letter reasons recorded so far.
func (e *env) dlq(t *testing.T) []string {
	t.Helper()
	s, err := e.js.Stream(t.Context(), mailq.StreamDLQ)
	require.NoError(t, err)
	info, err := s.Info(t.Context())
	require.NoError(t, err)
	var out []string
	for seq := info.State.FirstSeq; seq > 0 && seq <= info.State.LastSeq; seq++ {
		m, err := s.GetMsg(t.Context(), seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		require.NoError(t, err)
		out = append(out, m.Header.Get("Concord-Dlq-Reason"))
	}
	return out
}

func respondWith(r *corev1.DeliverMessageResponse) func(context.Context, call) (*corev1.DeliverMessageResponse, error) {
	return func(context.Context, call) (*corev1.DeliverMessageResponse, error) { return r, nil }
}

const wait = 10 * time.Second

const tick = 5 * time.Millisecond

func deliverRequest() *connect.Request[corev1.DeliverMessageRequest] {
	return connect.NewRequest(&corev1.DeliverMessageRequest{OrgId: orgA, MessageId: msgID(1), Attempt: 1})
}
