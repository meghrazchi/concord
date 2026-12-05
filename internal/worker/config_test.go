package worker_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/mailq/natstest"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/worker"
)

var token = strings.Repeat("k", 40)

func loadConfig(t *testing.T, env map[string]string) (worker.Config, error) {
	t.Helper()
	full := map[string]string{
		"CONCORD_SERVICE_NAME": worker.ServiceName, "CONCORD_CORE_URL": "http://core:8080",
		"CONCORD_WORKER_TOKEN": token, "CONCORD_NATS_URL": "nats://nats:4222",
	}
	for k, v := range env {
		full[k] = v
	}
	var cfg worker.Config
	err := config.Load(&cfg, config.WithEnvironment(full))
	return cfg, err
}

func TestConfigDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := loadConfig(t, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"tx", "mkt"}, cfg.Lanes)
	assert.Equal(t, 8, cfg.MaxDeliver)
	assert.Equal(t, 24, cfg.FinalRetries)
	assert.Equal(t, 90*time.Second, cfg.AckWait())
}

func TestConfigValidation(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"core url":       {map[string]string{"CONCORD_CORE_URL": "core:8080"}, "CONCORD_CORE_URL"},
		"token":          {map[string]string{"CONCORD_WORKER_TOKEN": "short"}, "CONCORD_WORKER_TOKEN"},
		"nats url":       {map[string]string{"CONCORD_NATS_URL": "http://x"}, "CONCORD_NATS_URL"},
		"prod nats auth": {map[string]string{"CONCORD_ENV": "prod"}, "CONCORD_NATS_URL"},
		"unknown lane":   {map[string]string{"CONCORD_WORKER_LANES": "tx,ops"}, "CONCORD_WORKER_LANES"},
		"no lane":        {map[string]string{"CONCORD_WORKER_LANES": ","}, "CONCORD_WORKER_LANES"},
		"concurrency":    {map[string]string{"CONCORD_WORKER_TX_CONCURRENCY": "0"}, "CONCORD_WORKER_TX_CONCURRENCY"},
		"max deliver":    {map[string]string{"CONCORD_WORKER_MAX_DELIVER": "0"}, "CONCORD_WORKER_MAX_DELIVER"},
		"ack pending":    {map[string]string{"CONCORD_WORKER_ORG_INFLIGHT": "10", "CONCORD_WORKER_ORG_MAX_ACK_PENDING": "5"}, "CONCORD_WORKER_ORG_MAX_ACK_PENDING"},
		"call timeout":   {map[string]string{"CONCORD_WORKER_CALL_TIMEOUT": "0s"}, "CONCORD_WORKER_CALL_TIMEOUT"},
		// Regression: the core serves DeliveryService for at most
		// mailq.MaxDeliverCallTimeout; a longer call would be cut short.
		"call over core bound": {map[string]string{"CONCORD_WORKER_CALL_TIMEOUT": "6m"}, "CONCORD_WORKER_CALL_TIMEOUT"},
		"final retries":        {map[string]string{"CONCORD_WORKER_FINAL_RETRIES": "-1"}, "CONCORD_WORKER_FINAL_RETRIES"},
		"backoff order":        {map[string]string{"CONCORD_WORKER_BACKOFF_MIN": "1m", "CONCORD_WORKER_BACKOFF_MAX": "1s"}, "CONCORD_WORKER_BACKOFF_MAX"},
		"inactive thresh":      {map[string]string{"CONCORD_WORKER_CONSUMER_INACTIVE_THRESHOLD": "1s"}, "CONCORD_WORKER_CONSUMER_INACTIVE_THRESHOLD"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := loadConfig(t, tc.env)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), token)
		})
	}
}

// TestSetupRunsTheWorker runs concord-worker through the shared bootstrap:
// readiness follows NATS connectivity and shutdown is clean.
func TestSetupRunsTheWorker(t *testing.T) {
	t.Parallel()
	s := natstest.Start(t)
	cfg, err := loadConfig(t, map[string]string{
		"CONCORD_NATS_URL": s.ClientURL(), "CONCORD_HTTP_ADDR": "localhost:0", "CONCORD_ADMIN_ADDR": "127.0.0.1:0",
		"CONCORD_SHUTDOWN_DRAIN_DELAY": "0s",
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	admin := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() {
		done <- service.Run(ctx, service.Options{
			Config: cfg.Base, Logs: io.Discard, Setup: worker.Setup(cfg),
			OnListening: func(_, a net.Addr) { admin <- a },
		})
	}()
	var addr net.Addr
	select {
	case addr = <-admin:
	case err := <-done:
		t.Fatalf("worker exited: %v", err)
	}
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://%s/readyz", addr), http.NoBody)
		if err != nil {
			return false
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, wait, 10*time.Millisecond)
	cancel()
	require.NoError(t, <-done)
}

func TestCoreClientPresentsTheServiceToken(t *testing.T) {
	t.Parallel()
	got := make(chan string, 1)
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true) // the core serves h2c
	srv := http.Server{Protocols: &protocols, ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNotFound)
	})}
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	cfg := worker.Config{CoreURL: "http://" + ln.Addr().String(), WorkerToken: token}
	_, err = worker.NewCoreClient(&cfg).DeliverMessage(t.Context(), deliverRequest())
	require.Error(t, err)
	assert.Equal(t, "Bearer "+token, <-got)
	assert.NotNil(t, worker.NewCoreHTTPClient("https://core:8443"))
}
