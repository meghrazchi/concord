package consoleserver_test

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/consoleserver"
	"github.com/meghrazchi/concord/internal/platform/service"
)

// writeExport writes the export of exportFS and its headers.json into the
// ko data layout (site/, headers.json) below a temporary directory.
func writeExport(t *testing.T, headers string) string {
	t.Helper()
	kodata := t.TempDir()
	for name, file := range exportFS() {
		target := filepath.Join(kodata, "site", filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o750))
		require.NoError(t, os.WriteFile(target, file.Data, 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(kodata, "headers.json"), []byte(headers), 0o600))
	return kodata
}

func baseEnviron(extra map[string]string) map[string]string {
	environ := map[string]string{
		"CONCORD_HTTP_ADDR": "127.0.0.1:0", "CONCORD_ADMIN_ADDR": "127.0.0.1:0", "CONCORD_SHUTDOWN_DRAIN_DELAY": "0s",
	}
	for k, v := range extra {
		environ[k] = v
	}
	return environ
}

func TestRunConfigErrorsWithoutAnExport(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer
	code := consoleserver.Run(t.Context(), service.Program{Name: "concord-console", Stderr: &stderr}, baseEnviron(nil))
	assert.Equal(t, service.ExitConfigError, code)
	assert.Contains(t, stderr.String(), "CONCORD_CONSOLE_SITE_DIR")
}

// runUntilListening runs the server and returns its public and admin
// addresses and the exit code channel; the server stops with the test.
func runUntilListening(t *testing.T, environ map[string]string) (public, admin net.Addr, stop func() int) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	addrs := make(chan [2]net.Addr, 1)
	done := make(chan int, 1)
	program := service.Program{
		Name: "concord-console", Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{},
		OnListening: func(p, a net.Addr) { addrs <- [2]net.Addr{p, a} },
	}
	go func() { done <- consoleserver.Run(ctx, program, environ) }()
	t.Cleanup(cancel)
	select {
	case a := <-addrs:
		return a[0], a[1], func() int { cancel(); return <-done }
	case code := <-done:
		t.Fatalf("server exited with %d", code)
	case <-time.After(10 * time.Second): // timing: only waits for startup
		t.Fatal("server did not start")
	}
	return nil, nil, nil
}

// answer is the part of a response the tests look at.
type answer struct {
	status int
	header http.Header
}

func fetch(t *testing.T, url string) answer {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	require.NoError(t, err)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return answer{status: resp.StatusCode, header: resp.Header}
}

func TestRunServesTheExportFromTheKoDataDirectory(t *testing.T) {
	t.Parallel()
	kodata := writeExport(t, headersJSON)
	public, admin, stop := runUntilListening(t, baseEnviron(map[string]string{"KO_DATA_PATH": kodata, "CONCORD_ENV": "prod"}))

	page := fetch(t, fmt.Sprintf("http://%s/login/", public))
	assert.Equal(t, http.StatusOK, page.status)
	assert.Equal(t, consolePolicy, page.header.Get("Content-Security-Policy"))
	assert.Equal(t, hsts, page.header.Get("Strict-Transport-Security"), "outside dev")
	assert.Equal(t, http.StatusNotFound, fetch(t, fmt.Sprintf("http://%s/.env", public)).status)
	assert.Equal(t, http.StatusPermanentRedirect, fetch(t, fmt.Sprintf("http://%s/login", public)).status)
	assert.Equal(t, http.StatusOK, fetch(t, fmt.Sprintf("http://%s/livez", admin)).status)
	assert.Equal(t, http.StatusOK, fetch(t, fmt.Sprintf("http://%s/readyz", admin)).status)
	assert.Equal(t, http.StatusOK, fetch(t, fmt.Sprintf("http://%s/metrics", admin)).status)
	assert.Equal(t, http.StatusNotFound, fetch(t, fmt.Sprintf("http://%s/livez", public)).status, "the admin port is not the public one")
	assert.Equal(t, service.ExitOK, stop(), "shuts down gracefully when asked to")
}

func TestRunDevSendsNoStrictTransportSecurity(t *testing.T) {
	t.Parallel()
	kodata := writeExport(t, headersJSON)
	public, _, _ := runUntilListening(t, baseEnviron(map[string]string{
		"CONCORD_CONSOLE_SITE_DIR": filepath.Join(kodata, "site"), "CONCORD_CONSOLE_HEADERS_FILE": filepath.Join(kodata, "headers.json"),
	}))
	assert.Empty(t, fetch(t, fmt.Sprintf("http://%s/", public)).header.Get("Strict-Transport-Security"))
}

func TestRunFailsLoudlyOnABrokenExport(t *testing.T) {
	t.Parallel()
	for name, damage := range map[string]func(kodata string) error{
		"no headers file": func(kodata string) error { return os.Remove(filepath.Join(kodata, "headers.json")) },
		"no site":         func(kodata string) error { return os.RemoveAll(filepath.Join(kodata, "site")) },
		"no 404 page":     func(kodata string) error { return os.Remove(filepath.Join(kodata, "site", "404.html")) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			kodata := writeExport(t, headersJSON)
			require.NoError(t, damage(kodata))
			var stdout bytes.Buffer
			code := consoleserver.Run(t.Context(), service.Program{Name: "concord-console", Stdout: &stdout}, baseEnviron(map[string]string{"KO_DATA_PATH": kodata}))
			assert.Equal(t, service.ExitRuntime, code)
			assert.Contains(t, stdout.String(), "service failed to start")
		})
	}
}
