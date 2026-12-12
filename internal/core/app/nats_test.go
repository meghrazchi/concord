package app_test

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/mailq"
	"github.com/meghrazchi/concord/internal/platform/mailq/natstest"
)

var testWorkerToken = strings.Repeat("t", 48)

func natsEnv(extra map[string]string) map[string]string {
	env := map[string]string{
		"CONCORD_DISPATCH_DRIVER": "nats", "CONCORD_KEYS_DRIVER": "memory", "CONCORD_RELAY_ADDR": "x:25",
		"CONCORD_NATS_URL": "nats://nats:4222", "CONCORD_WORKER_TOKEN": testWorkerToken,
	}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

func TestNATSConfig(t *testing.T) {
	t.Parallel()
	cfg, err := load(t, natsEnv(nil))
	require.NoError(t, err)
	assert.Equal(t, 1, cfg.NATSReplicas)
	assert.Equal(t, "file", cfg.NATSStorage)
	assert.Equal(t, 30*time.Minute, cfg.NATSDuplicateWindow)
	assert.Equal(t, 5*time.Second, cfg.NATSPublishTimeout)

	cases := map[string]struct {
		env  map[string]string
		want []string
	}{
		"needs relay":  {map[string]string{"CONCORD_RELAY_ADDR": ""}, []string{"CONCORD_RELAY_ADDR"}},
		"needs url":    {map[string]string{"CONCORD_NATS_URL": ""}, []string{"CONCORD_NATS_URL"}},
		"bad url":      {map[string]string{"CONCORD_NATS_URL": "http://u:hunter2@nats"}, []string{"CONCORD_NATS_URL"}},
		"needs token":  {map[string]string{"CONCORD_WORKER_TOKEN": "short"}, []string{"CONCORD_WORKER_TOKEN"}},
		"bad replicas": {map[string]string{"CONCORD_NATS_REPLICAS": "2"}, []string{"CONCORD_NATS_*"}},
		// Regression: a window not longer than the outbox lease plus poll
		// interval never catches the relay's replay of a published entry.
		"dup window = lease": {map[string]string{"CONCORD_NATS_DUPLICATE_WINDOW": "2m"}, []string{"CONCORD_NATS_DUPLICATE_WINDOW"}},
		"publish timeout":    {map[string]string{"CONCORD_NATS_PUBLISH_TIMEOUT": "0s"}, []string{"CONCORD_NATS_PUBLISH_TIMEOUT"}},
		"negative max":       {map[string]string{"CONCORD_NATS_MAX_BYTES": "-1"}, []string{"CONCORD_NATS_MAX_BYTES"}},
		"prod storage":       {map[string]string{"CONCORD_ENV": "prod", "CONCORD_NATS_STORAGE": "memory"}, []string{"CONCORD_NATS_STORAGE", "CONCORD_NATS_REPLICAS", "CONCORD_NATS_URL"}},
		"prod needs creds":   {map[string]string{"CONCORD_ENV": "prod", "CONCORD_NATS_REPLICAS": "3"}, []string{"CONCORD_NATS_URL"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := load(t, natsEnv(tc.env))
			require.Error(t, err)
			for _, w := range tc.want {
				assert.Contains(t, err.Error(), w)
			}
			assert.NotContains(t, err.Error(), "hunter2")
			assert.NotContains(t, err.Error(), testWorkerToken)
		})
	}
}

func natsConfig(url string) app.Config {
	cfg := memoryConfig()
	cfg.DispatchDriver, cfg.RelayAddr, cfg.RelayTLS = "nats", "127.0.0.1:1", "none"
	cfg.NATSURL, cfg.NATSReplicas, cfg.NATSStorage = url, 1, "memory"
	cfg.NATSPublishTimeout, cfg.WorkerToken = time.Second, testWorkerToken
	return cfg
}

// TestWireNATSDispatch sends a message through the core with nats dispatch:
// the relay publishes it to CONCORD_TX and DeliveryService delivers it for
// the worker's token only.
func TestWireNATSDispatch(t *testing.T) {
	t.Parallel()
	natsServer := natstest.Start(t)
	cfg := natsConfig(natsServer.ClientURL())
	core, logs := wired(t, cfg)
	require.NotNil(t, core.Relay)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(logs, logging.Options{})))
	stop := core.Start(t.Context(), logging.New(io.Discard, logging.Options{}))
	t.Cleanup(func() { require.NoError(t, stop(t.Context())) })

	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	msgs := corev1connect.NewMessageServiceClient(srv.Client(), srv.URL)
	sent, err := msgs.SendMessage(t.Context(), bearer(&corev1.SendMessageRequest{
		From: "App <app@acme.test>", To: []string{"user@example.org"},
		Subject: "Hello", Text: "Hi there", IdempotencyKey: "nats-wire-1",
	}))
	require.NoError(t, err)
	id := sent.Msg.GetMessageId()

	nc := natstest.Connect(t, natsServer)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		st, err := js.Stream(t.Context(), mailq.StreamTx)
		if err != nil {
			return false
		}
		info, err := st.Info(t.Context())
		return err == nil && info.State.Msgs == 1
	}, 10*time.Second, 20*time.Millisecond, "the relay publishes the entry")
	st, err := js.Stream(t.Context(), mailq.StreamTx)
	require.NoError(t, err)
	raw, err := st.GetMsg(t.Context(), 1)
	require.NoError(t, err)
	env, err := mailq.Unmarshal(raw.Data)
	require.NoError(t, err)
	assert.Equal(t, id, env.MessageID)

	deliv := corev1connect.NewDeliveryServiceClient(srv.Client(), srv.URL)
	req := func(token string, final bool) *connect.Request[corev1.DeliverMessageRequest] {
		r := connect.NewRequest(&corev1.DeliverMessageRequest{OrgId: env.OrgID, MessageId: id, Attempt: 1, FinalAttempt: final})
		authn.SetBearerToken(r.Header(), token)
		return r
	}
	_, err = deliv.DeliverMessage(t.Context(), req(seedKey, false))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "a tenant key cannot call DeliveryService")

	// The relay address refuses connections: retryable until the final attempt.
	_, err = deliv.DeliverMessage(t.Context(), req(testWorkerToken, false))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	resp, err := deliv.DeliverMessage(t.Context(), req(testWorkerToken, true))
	require.NoError(t, err)
	assert.True(t, resp.Msg.GetGaveUp())
	assert.Equal(t, uint32(1), resp.Msg.GetOutcomes().GetBounced())
}

func TestBuildNATSErrors(t *testing.T) {
	t.Parallel()
	cfg := natsConfig("nats://127.0.0.1:1")
	cfg.NATSReplicas = 2
	_, err := app.Build(t.Context(), cfg, nil)
	require.ErrorContains(t, err, "CONCORD_NATS_")

	cfg = natsConfig("nats://127.0.0.1:1")
	cfg.WorkerToken = "short"
	d, err := app.Build(t.Context(), cfg, nil)
	require.NoError(t, err, "NATS connects in the background")
	t.Cleanup(func() { _ = d.Close(t.Context()) })
	_, err = app.Wire(cfg, d, logging.New(io.Discard, logging.Options{}))
	require.ErrorContains(t, err, "CONCORD_WORKER_TOKEN")

	cfg.WorkerToken = ""
	_, err = app.Wire(cfg, d, logging.New(io.Discard, logging.Options{}))
	require.ErrorContains(t, err, "CONCORD_WORKER_TOKEN", "nats dispatch never serves DeliveryService without the token")
}

func TestInvalidationConfig(t *testing.T) {
	t.Parallel()
	cfg, err := load(t, nil)
	require.NoError(t, err)
	assert.Equal(t, "memory", cfg.InvalidationDriver, "development defaults to the in-process bus")

	_, err = load(t, map[string]string{"CONCORD_INVALIDATION_DRIVER": "nats", "CONCORD_NATS_URL": "nats://nats:4222"})
	require.NoError(t, err, "the bus alone needs only the connection")

	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"unknown driver": {map[string]string{"CONCORD_INVALIDATION_DRIVER": "x"}, "CONCORD_INVALIDATION_DRIVER"},
		"nats needs url": {map[string]string{"CONCORD_INVALIDATION_DRIVER": "nats"}, "CONCORD_NATS_URL"},
		"nats bad url":   {map[string]string{"CONCORD_INVALIDATION_DRIVER": "nats", "CONCORD_NATS_URL": "http://u:hunter2@nats"}, "CONCORD_NATS_URL"},
		"prod needs nats": {
			map[string]string{"CONCORD_ENV": "prod", "CONCORD_INVALIDATION_DRIVER": "memory"}, "CONCORD_INVALIDATION_DRIVER: must be nats",
		},
	} {
		_, err := load(t, tc.env)
		require.ErrorContains(t, err, tc.want, name)
		assert.NotContains(t, err.Error(), "hunter2", name)
	}
}

func TestBuildInvalidationBus(t *testing.T) {
	t.Parallel()
	memoryCfg := memoryConfig()
	drivers, err := app.Build(t.Context(), memoryCfg, nil)
	require.NoError(t, err)
	assert.NotNil(t, drivers.Invalidations, "an empty driver is the in-process bus")

	memoryCfg.InvalidationDriver = "x"
	_, err = app.Build(t.Context(), memoryCfg, nil)
	require.ErrorContains(t, err, "CONCORD_INVALIDATION_DRIVER")

	srv := natstest.Start(t)
	natsCfg := natsConfig(srv.ClientURL())
	natsCfg.InvalidationDriver = "nats"
	drivers, err = app.Build(t.Context(), natsCfg, nil)
	require.NoError(t, err)
	require.NotNil(t, drivers.Invalidations)
	require.NoError(t, drivers.Close(t.Context()), "one drained connection serves the dispatcher and the bus")

	alone := natsConfig("nats://127.0.0.1:1")
	alone.DispatchDriver, alone.InvalidationDriver = "", "nats"
	drivers, err = app.Build(t.Context(), alone, nil)
	require.NoError(t, err, "NATS connects in the background; the bus works over that connection alone")
	require.NotNil(t, drivers.Invalidations)
	_ = drivers.Close(t.Context())
}

func TestCoreRunsTheCredentialInvalidationLoop(t *testing.T) {
	t.Parallel()
	log := logging.New(io.Discard, logging.Options{})
	d, err := app.Build(t.Context(), memoryConfig(), log)
	require.NoError(t, err)
	core, err := app.Wire(memoryConfig(), d, log)
	require.NoError(t, err)
	assert.Contains(t, core.LoopNames(), "credential invalidation")

	stop := core.Start(t.Context(), log)
	require.NoError(t, stop(t.Context()))
}
