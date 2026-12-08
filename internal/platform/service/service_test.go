package service_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/server"
	"github.com/meghrazchi/concord/internal/platform/service"
)

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func testEnv() map[string]string {
	return map[string]string{
		"CONCORD_HTTP_ADDR":            "127.0.0.1:0",
		"CONCORD_ADMIN_ADDR":           "127.0.0.1:1",
		"CONCORD_SHUTDOWN_DRAIN_DELAY": "0s",
		"CONCORD_SHUTDOWN_TIMEOUT":     "5s",
	}
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(b)
}

func TestMainServesHealthAndMetricsUntilCanceled(t *testing.T) {
	t.Parallel()
	env := testEnv()
	env["CONCORD_ADMIN_ADDR"] = "127.0.0.1:0"
	// Admin and public both use port 0: give the admin a distinct host form.
	env["CONCORD_HTTP_ADDR"] = "localhost:0"
	logs := &syncBuffer{}
	ctx, cancel := context.WithCancel(t.Context())
	addrs := make(chan [2]net.Addr, 1)
	hookRan := make(chan struct{})
	code := make(chan int, 1)
	go func() {
		code <- service.Main(ctx, service.Program{
			Name:    "concord-test",
			Environ: env,
			Stdout:  logs,
			Setup: func(_ context.Context, d service.Deps) (http.Handler, error) {
				if err := d.Health.Register("dep", func(context.Context) error { return nil }); err != nil {
					return nil, err
				}
				d.OnShutdown(func(context.Context) error { close(hookRan); return nil })
				mux := http.NewServeMux()
				mux.HandleFunc("GET /hello", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hi") })
				return mux, nil
			},
			OnListening: func(public, admin net.Addr) { addrs <- [2]net.Addr{public, admin} },
		})
	}()
	a := <-addrs
	public, admin := "http://"+a[0].String(), "http://"+a[1].String()

	status, body := get(t, public+"/hello")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "hi", body)
	status, _ = get(t, admin+"/livez")
	assert.Equal(t, http.StatusOK, status)
	status, body = get(t, admin+"/readyz")
	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, `"dep":"ok"`)
	status, body = get(t, admin+"/metrics")
	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, "go_goroutines")
	// Every public request is measured with its route template (the
	// request SLOs and the canary analysis read it); health is not.
	assert.Contains(t, body, `http_server_request_duration_seconds_count{http_request_method="GET",`+
		`http_response_status_code="200",http_route="/hello"`)
	assert.Contains(t, body, `le="0.25"`, "second-scale buckets")
	assert.NotContains(t, body, `http_route="/livez"`)

	cancel()
	assert.Equal(t, service.ExitOK, <-code)
	<-hookRan
	out := logs.String()
	assert.Contains(t, out, `"service":"concord-test"`)
	assert.Contains(t, out, `"msg":"starting"`)
	assert.Contains(t, out, `"msg":"shutdown complete"`)
}

func TestMainDefaultHandlerIs404(t *testing.T) {
	t.Parallel()
	env := testEnv()
	env["CONCORD_HTTP_ADDR"] = "localhost:0"
	env["CONCORD_ADMIN_ADDR"] = "127.0.0.1:0"
	ctx, cancel := context.WithCancel(t.Context())
	addrs := make(chan net.Addr, 1)
	code := make(chan int, 1)
	go func() {
		code <- service.Main(ctx, service.Program{
			Name: "concord-test", Environ: env, Stdout: io.Discard,
			OnListening: func(public, _ net.Addr) { addrs <- public },
		})
	}()
	status, _ := get(t, "http://"+(<-addrs).String()+"/anything")
	assert.Equal(t, http.StatusNotFound, status)
	cancel()
	assert.Equal(t, service.ExitOK, <-code)
}

func TestMainConfigError(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer
	env := testEnv()
	env["CONCORD_ENV"] = "qa"
	code := service.Main(t.Context(), service.Program{Name: "concord-test", Environ: env, Stderr: &stderr})
	assert.Equal(t, service.ExitConfigError, code)
	assert.Contains(t, stderr.String(), "concord-test: ")
	assert.Contains(t, stderr.String(), "CONCORD_ENV")
}

func TestMainRuntimeErrors(t *testing.T) {
	t.Parallel()
	t.Run("setup fails", func(t *testing.T) {
		t.Parallel()
		logs := &syncBuffer{}
		code := service.Main(t.Context(), service.Program{
			Name: "concord-test", Environ: testEnv(), Stdout: logs,
			Setup: func(context.Context, service.Deps) (http.Handler, error) { return nil, errors.New("no db") },
		})
		assert.Equal(t, service.ExitRuntime, code)
		assert.Contains(t, logs.String(), "service failed to start")
		assert.Contains(t, logs.String(), "service: setup: no db", "the reason reaches the logs")
	})
	t.Run("listen fails", func(t *testing.T) {
		t.Parallel()
		var lc net.ListenConfig
		l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })
		env := testEnv()
		env["CONCORD_HTTP_ADDR"] = l.Addr().String()
		logs := &syncBuffer{}
		code := service.Main(t.Context(), service.Program{Name: "concord-test", Environ: env, Stdout: logs})
		assert.Equal(t, service.ExitRuntime, code)
		assert.Contains(t, logs.String(), "service stopped with error")
	})
}

func TestRunTelemetryError(t *testing.T) {
	t.Parallel()
	logs := &syncBuffer{}
	err := service.Run(t.Context(), service.Options{Config: config.Base{}, Logs: logs})
	require.ErrorContains(t, err, "telemetry")
	assert.Contains(t, logs.String(), "service failed to start")
	assert.Contains(t, logs.String(), err.Error(), "the reason reaches the logs")
}

func TestRunWithCustomServerConfig(t *testing.T) {
	t.Parallel()
	var cfg config.Base
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(map[string]string{
		"CONCORD_SERVICE_NAME": "concord-test", "CONCORD_HTTP_ADDR": "localhost:0", "CONCORD_ADMIN_ADDR": "127.0.0.1:0",
		"CONCORD_SHUTDOWN_DRAIN_DELAY": "10ms",
	})))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- service.Run(ctx, service.Options{
			Config: cfg, Logs: io.Discard, ServerConfig: server.Config{ReadHeaderTimeout: time.Second},
			OnListening: func(net.Addr, net.Addr) { close(ready) },
		})
	}()
	<-ready
	cancel()
	require.NoError(t, <-done)
}
