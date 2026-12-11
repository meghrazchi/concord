package main

import (
	"context"
	"fmt"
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
	"github.com/meghrazchi/concord/internal/inbox"
	"github.com/meghrazchi/concord/internal/inbox/hook"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
)

var long = strings.Repeat("x", 40)

// emptyCore answers InboxSyncService with no domains.
type emptyCore struct {
	corev1connect.UnimplementedInboxSyncServiceHandler
}

func (emptyCore) ListInboundDomains(context.Context, *connect.Request[corev1.ListInboundDomainsRequest]) (
	*connect.Response[corev1.ListInboundDomainsResponse], error,
) {
	return connect.NewResponse(&corev1.ListInboundDomainsResponse{}), nil
}

func h2cServer(t *testing.T, h http.Handler) string {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = &p
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.URL
}

func env(extra map[string]string) map[string]string {
	e := map[string]string{
		"CONCORD_SERVICE_NAME": "inbox", "CONCORD_CORE_URL": "http://core:8080", "CONCORD_INBOX_TOKEN": long,
		"CONCORD_STALWART_URL": "http://stalwart:8080", "CONCORD_STALWART_SECRET": long,
		"CONCORD_INBOX_HOOK_SECRET": long, "CONCORD_CLAMD_ADDR": "127.0.0.1:1",
	}
	for k, v := range extra {
		e[k] = v
	}
	return e
}

func TestRunConfigError(t *testing.T) {
	t.Parallel()
	assert.Equal(t, service.ExitConfigError, run(t.Context(), env(map[string]string{"CONCORD_INBOX_TOKEN": "short"})))
}

// serve runs concord-inbox through the shared bootstrap against a fake
// core and returns its public and admin addresses. extra overrides the
// environment; an empty value removes the variable.
func serve(t *testing.T, extra map[string]string) (public, admin net.Addr) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewInboxSyncServiceHandler(emptyCore{}))
	coreURL := h2cServer(t, mux)
	stalwartURL := h2cServer(t, http.NotFoundHandler())
	environ := env(map[string]string{
		"CONCORD_CORE_URL": coreURL, "CONCORD_STALWART_URL": stalwartURL,
		"CONCORD_HTTP_ADDR": "localhost:0", "CONCORD_ADMIN_ADDR": "127.0.0.1:0", "CONCORD_SHUTDOWN_DRAIN_DELAY": "0s",
	})
	for k, v := range extra {
		if v == "" {
			delete(environ, k)
		} else {
			environ[k] = v
		}
	}
	var cfg inbox.Config
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(environ)))
	ctx, cancel := context.WithCancel(t.Context())
	addrs := make(chan [2]net.Addr, 1)
	done := make(chan error, 1)
	go func() {
		done <- service.Run(ctx, service.Options{
			Config: cfg.Base, Logs: io.Discard, Setup: inbox.Setup(cfg),
			OnListening: func(p, a net.Addr) { addrs <- [2]net.Addr{p, a} },
		})
	}()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	select {
	case a := <-addrs:
		return a[0], a[1]
	case err := <-done:
		t.Fatalf("inbox exited: %v", err)
	case <-time.After(10 * time.Second): // timing: only waits for startup
		t.Fatal("inbox did not start")
	}
	return nil, nil
}

func do(t *testing.T, method, url, auth string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader("{}"))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	resp, err := http.DefaultClient.Do(req) // shared-transport-ok: the requests go to the app's real listeners, not an httptest server
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

func TestServeHookAndReadiness(t *testing.T) {
	t.Parallel()
	public, admin := serve(t, nil)
	hookURL := fmt.Sprintf("http://%s%s", public, hook.Path)
	assert.Equal(t, http.StatusUnauthorized, do(t, http.MethodPost, hookURL, strings.Repeat("y", 40)))
	assert.Equal(t, http.StatusUnauthorized, do(t, http.MethodPost, hookURL, ""))
	assert.Equal(t, http.StatusNotFound, do(t, http.MethodPost, fmt.Sprintf("http://%s/other", public), long))
	// The core answers, so /readyz is ok even with clamd down (advisory).
	assert.Equal(t, http.StatusOK, do(t, http.MethodGet, fmt.Sprintf("http://%s/readyz", admin), ""))
}

// TestServeByRole runs each split role with only its own settings: the
// hook role serves the hook without Stalwart credentials, and the
// reconcile role serves no hook and needs no hook secret or clamd.
func TestServeByRole(t *testing.T) {
	t.Parallel()
	public, admin := serve(t, map[string]string{
		"CONCORD_INBOX_ROLE": inbox.RoleHook, "CONCORD_STALWART_URL": "", "CONCORD_STALWART_SECRET": "",
	})
	assert.Equal(t, http.StatusUnauthorized, do(t, http.MethodPost, fmt.Sprintf("http://%s%s", public, hook.Path), ""))
	assert.Equal(t, http.StatusOK, do(t, http.MethodGet, fmt.Sprintf("http://%s/readyz", admin), ""))

	public, admin = serve(t, map[string]string{
		"CONCORD_INBOX_ROLE": inbox.RoleReconcile, "CONCORD_INBOX_HOOK_SECRET": "", "CONCORD_CLAMD_ADDR": "",
	})
	assert.Equal(t, http.StatusNotFound, do(t, http.MethodPost, fmt.Sprintf("http://%s%s", public, hook.Path), long))
	assert.Equal(t, http.StatusOK, do(t, http.MethodGet, fmt.Sprintf("http://%s/readyz", admin), ""))
}
