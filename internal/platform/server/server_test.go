package server_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/health"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/server"
)

func TestNewAppliesDefaults(t *testing.T) {
	t.Parallel()
	httpServer := server.New(":1", http.NotFoundHandler(), server.Config{})
	def := server.DefaultConfig()
	assert.Equal(t, def.ReadHeaderTimeout, httpServer.ReadHeaderTimeout)
	assert.Equal(t, def.ReadTimeout, httpServer.ReadTimeout)
	assert.Equal(t, def.WriteTimeout, httpServer.WriteTimeout)
	assert.Equal(t, def.IdleTimeout, httpServer.IdleTimeout)
	assert.Equal(t, def.MaxHeaderBytes, httpServer.MaxHeaderBytes)
	assert.True(t, httpServer.Protocols.HTTP1())
	assert.True(t, httpServer.Protocols.UnencryptedHTTP2())

	custom := server.Config{ReadHeaderTimeout: time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 3 * time.Second, IdleTimeout: 4 * time.Second, MaxHeaderBytes: 5}
	httpServer = server.New(":1", http.NotFoundHandler(), custom)
	assert.Equal(t, time.Second, httpServer.ReadHeaderTimeout)
	assert.Equal(t, 2*time.Second, httpServer.ReadTimeout)
	assert.Equal(t, 3*time.Second, httpServer.WriteTimeout)
	assert.Equal(t, 4*time.Second, httpServer.IdleTimeout)
	assert.Equal(t, 5, httpServer.MaxHeaderBytes)
}

func httpGet(t *testing.T, c *http.Client, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	require.NoError(t, err)
	resp, err := c.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(b)
}

func TestRunGracefulShutdown(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	started := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /slow", func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "done")
	})
	mux.HandleFunc("GET /proto", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	})
	api := server.New("127.0.0.1:0", mux, server.Config{})

	checker := health.New(time.Second)
	adminMux := http.NewServeMux()
	checker.Mount(adminMux)
	admin := server.New("127.0.0.1:0", adminMux, server.Config{})

	addrs := make(chan map[*http.Server]net.Addr, 1)
	var hookCalls atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- server.Run(ctx, server.Options{
			Servers:         []*http.Server{api},
			Admin:           admin,
			StartDraining:   checker.StartDraining,
			Hooks:           []server.Hook{func(context.Context) error { hookCalls.Add(1); return nil }},
			DrainDelay:      300 * time.Millisecond,
			ShutdownTimeout: 5 * time.Second,
			Logger:          logging.Discard(),
			OnListening:     func(a map[*http.Server]net.Addr) { addrs <- a },
		})
	}()
	got := <-addrs
	apiURL := "http://" + got[api].String()
	adminURL := "http://" + got[admin].String()
	client := &http.Client{Timeout: 5 * time.Second}

	code, _ := httpGet(t, client, adminURL+"/readyz")
	assert.Equal(t, http.StatusOK, code)

	// h2c: a prior-knowledge HTTP/2 client is accepted on the plain listener.
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	h2c := &http.Client{Transport: &http.Transport{Protocols: &p}}
	code, body := httpGet(t, h2c, apiURL+"/proto")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "HTTP/2.0", body)

	slowResult := make(chan string, 1)
	go func() {
		slowResult <- rawGet(client, apiURL+"/slow")
	}()
	<-started

	cancel()
	require.Eventually(t, func() bool {
		c, _ := httpGet(t, client, adminURL+"/readyz")
		return c == http.StatusServiceUnavailable
	}, 2*time.Second, 10*time.Millisecond, "readyz must fail as soon as shutdown starts")

	close(release)
	assert.Equal(t, "done", <-slowResult, "in-flight request completes")
	require.NoError(t, <-done)
	assert.Equal(t, int32(1), hookCalls.Load())

	assert.Contains(t, rawGet(client, apiURL+"/proto"), "error:", "listener is closed")
}

// rawGet is safe to call from any goroutine: it reports failures in its result.
func rawGet(c *http.Client, url string) string {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, http.NoBody)
	if err != nil {
		return "error: " + err.Error()
	}
	resp, err := c.Do(req)
	if err != nil {
		return "error: " + err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "error: " + err.Error()
	}
	return string(b)
}

func TestRunReportsHookAndShutdownErrors(t *testing.T) {
	t.Parallel()
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	started := make(chan struct{})
	api := server.New("127.0.0.1:0", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(started)
		<-block
	}), server.Config{})
	addrs := make(chan map[*http.Server]net.Addr, 1)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- server.Run(ctx, server.Options{
			Servers:         []*http.Server{api},
			Hooks:           []server.Hook{func(context.Context) error { return errors.New("flush failed") }},
			ShutdownTimeout: 100 * time.Millisecond,
			OnListening:     func(a map[*http.Server]net.Addr) { addrs <- a },
		})
	}()
	url := "http://" + (<-addrs)[api].String()
	go rawGet(http.DefaultClient, url)
	<-started
	cancel()
	err := <-done
	require.Error(t, err)
	assert.Contains(t, err.Error(), "flush failed")
	require.ErrorIs(t, err, context.DeadlineExceeded, "stuck request exceeds the budget")
}

func TestRunListenError(t *testing.T) {
	t.Parallel()
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	free := server.New("127.0.0.1:0", http.NotFoundHandler(), server.Config{})
	taken := server.New(l.Addr().String(), http.NotFoundHandler(), server.Config{})
	err = server.Run(t.Context(), server.Options{Servers: []*http.Server{free}, Admin: taken})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "listen")
}

func TestRunNoServers(t *testing.T) {
	t.Parallel()
	require.ErrorIs(t, server.Run(t.Context(), server.Options{}), server.ErrNoServers)
}

func TestRunAdminOnlyStopsOnParentCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	admin := server.New("127.0.0.1:0", http.NotFoundHandler(), server.Config{})
	done := make(chan error, 1)
	go func() {
		done <- server.Run(ctx, server.Options{Admin: admin, OnListening: func(map[*http.Server]net.Addr) { cancel() }})
	}()
	require.NoError(t, <-done)
}
