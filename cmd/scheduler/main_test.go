package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/scheduler"
)

var long = strings.Repeat("x", 40)

// idleCore answers every claim with no schedules.
type idleCore struct {
	corev1connect.UnimplementedSchedulerServiceHandler
}

func (idleCore) ClaimDueSchedules(context.Context, *connect.Request[corev1.ClaimDueSchedulesRequest]) (
	*connect.Response[corev1.ClaimDueSchedulesResponse], error,
) {
	return connect.NewResponse(&corev1.ClaimDueSchedulesResponse{}), nil
}

func h2cServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = &protocols
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestRunConfigError(t *testing.T) {
	t.Parallel()
	environ := map[string]string{"CONCORD_CORE_URL": "http://core:8080", "CONCORD_SCHEDULER_TOKEN": "short"}
	assert.Equal(t, service.ExitConfigError, run(t.Context(), environ))
}

func TestServeClaimsAndIsReady(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewSchedulerServiceHandler(idleCore{}))
	environ := map[string]string{
		"CONCORD_SERVICE_NAME": scheduler.ServiceName, "CONCORD_CORE_URL": h2cServer(t, mux), "CONCORD_SCHEDULER_TOKEN": long,
		"CONCORD_HTTP_ADDR": "localhost:0", "CONCORD_ADMIN_ADDR": "127.0.0.1:0", "CONCORD_SHUTDOWN_DRAIN_DELAY": "0s",
	}
	var cfg scheduler.Config
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(environ)))
	ctx, cancel := context.WithCancel(t.Context())
	addrs := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() {
		done <- service.Run(ctx, service.Options{
			Config: cfg.Base, Logs: io.Discard, Setup: scheduler.Setup(cfg),
			OnListening: func(_, admin net.Addr) { addrs <- admin },
		})
	}()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	var admin net.Addr
	select {
	case admin = <-addrs:
	case err := <-done:
		t.Fatalf("scheduler exited: %v", err)
	case <-time.After(10 * time.Second): // timing: only waits for startup
		t.Fatal("scheduler did not start")
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+admin.String()+"/readyz", http.NoBody)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req) // shared-transport-ok: the request goes to the app's real listener, not an httptest server
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}
