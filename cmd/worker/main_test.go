package main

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

	"github.com/meghrazchi/concord/internal/ops/kumoevents"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/mailq/natstest"
	"github.com/meghrazchi/concord/internal/platform/service"
)

var long = strings.Repeat("x", 32)

// env returns a valid worker environment plus extra.
func env(extra map[string]string) map[string]string {
	e := map[string]string{
		"CONCORD_SERVICE_NAME": "w", "CONCORD_CORE_URL": "http://core:8080",
		"CONCORD_WORKER_TOKEN": long, "CONCORD_NATS_URL": "nats://nats:4222",
	}
	for k, v := range extra {
		e[k] = v
	}
	return e
}

func TestConfig(t *testing.T) {
	t.Parallel()
	var cfg workerConfig
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(env(nil))))
	assert.False(t, cfg.Kumo.Enabled())

	err := config.Load(&cfg, config.WithEnvironment(env(map[string]string{
		"CONCORD_KUMO_HOOK_SECRET": "short", "CONCORD_WORKER_TOKEN": "tiny",
	})))
	require.ErrorIs(t, err, config.ErrInvalid)
	for _, v := range []string{"CONCORD_KUMO_HOOK_SECRET", "CONCORD_WORKER_TOKEN"} {
		assert.Contains(t, err.Error(), v)
	}
	assert.Equal(t, 1, strings.Count(err.Error(), "CONCORD_WORKER_TOKEN"), "each variable is checked once")
	assert.NotContains(t, err.Error(), "short", "values are never echoed")
	assert.NotContains(t, err.Error(), "CONCORD_SERVICE_TOKEN", "the worker has one token")

	require.NoError(t, config.Load(&cfg, config.WithEnvironment(env(map[string]string{"CONCORD_KUMO_HOOK_SECRET": long}))))
	assert.True(t, cfg.Kumo.Enabled())
	k := cfg.kumo()
	assert.Equal(t, "http://core:8080", k.CoreURL, "the hook uses the worker's CONCORD_CORE_URL")
	assert.Equal(t, long, k.WorkerToken, "the hook uses the worker's CONCORD_WORKER_TOKEN")
}

func TestRunConfigError(t *testing.T) {
	t.Parallel()
	assert.Equal(t, service.ExitConfigError, run(context.Background(), nil, map[string]string{"CONCORD_KUMO_HOOK_SECRET": "short"}))
	assert.Equal(t, service.ExitConfigError, run(context.Background(), []string{"dlq-replay"}, map[string]string{}),
		"subcommands need a valid configuration too")
}

func TestRunCommand(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 0, run(context.Background(), []string{"help"}, env(nil)))
	assert.Equal(t, 2, run(context.Background(), []string{"nope"}, env(nil)))
}

// serve runs the worker through the shared bootstrap against an embedded
// NATS server and returns its public address.
func serve(t *testing.T, extra map[string]string) net.Addr {
	t.Helper()
	s := natstest.Start(t)
	var cfg workerConfig
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(env(mergeEnv(map[string]string{
		"CONCORD_NATS_URL": s.ClientURL(), "CONCORD_HTTP_ADDR": "localhost:0", "CONCORD_ADMIN_ADDR": "127.0.0.1:0",
		"CONCORD_SHUTDOWN_DRAIN_DELAY": "0s",
	}, extra)))))
	ctx, cancel := context.WithCancel(t.Context())
	public := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() {
		done <- service.Run(ctx, service.Options{
			Config: cfg.Worker.Base, Logs: io.Discard, Setup: setup(cfg),
			OnListening: func(p, _ net.Addr) { public <- p },
		})
	}()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	select {
	case a := <-public:
		return a
	case err := <-done:
		t.Fatalf("worker exited: %v", err)
		return nil
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not start")
		return nil
	}
}

func mergeEnv(a, b map[string]string) map[string]string {
	for k, v := range b {
		a[k] = v
	}
	return a
}

func postHook(t *testing.T, addr net.Addr, secret string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("http://%s%s", addr, kumoevents.Path), strings.NewReader("{}"))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

// TestSetupServesTheHookBesideTheConsumers runs the queue consumers and the
// KumoMTA log hook in one process.
func TestSetupServesTheHookBesideTheConsumers(t *testing.T) {
	t.Parallel()
	off := serve(t, nil)
	assert.Equal(t, http.StatusNotFound, postHook(t, off, long), "the hook is off without a secret")

	on := serve(t, map[string]string{"CONCORD_KUMO_HOOK_SECRET": long})
	assert.Equal(t, http.StatusUnauthorized, postHook(t, on, strings.Repeat("y", 32)))
}

func TestSetupRejectsABadCoreURLForTheHook(t *testing.T) {
	t.Parallel()
	cfg := workerConfig{Kumo: kumoevents.Config{HookSecret: long}}
	cfg.Worker.CoreURL, cfg.Worker.WorkerToken = "core:8080", long
	_, err := setup(cfg)(context.Background(), service.Deps{})
	require.ErrorContains(t, err, "CONCORD_CORE_URL")
}
