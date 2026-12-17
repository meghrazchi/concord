package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/platform/telemetry"
	"github.com/meghrazchi/concord/internal/staff"
)

// Fixture secrets: 40 repeated characters, never real values.
var (
	testAdminToken   = strings.Repeat("a", 40)
	testIngressToken = strings.Repeat("i", 40)
	testSessionKey   = strings.Repeat("s", 40)
)

// adminEnv is a valid staff MCP environment with one admin on the roster;
// override replaces or adds variables.
func adminEnv(t *testing.T, override map[string]string) map[string]string {
	t.Helper()
	roster := filepath.Join(t.TempDir(), "roster.json")
	require.NoError(t, os.WriteFile(roster, []byte(`{"staff":[{"id":"stf-ada","subject":"ada@corp.test","role":"admin"}]}`), 0o600))
	env := map[string]string{
		"CONCORD_SERVICE_NAME": "x", "CONCORD_CORE_URL": "http://core:8080",
		"CONCORD_MCP_PUBLIC_URL": "https://staff.example.com", "CONCORD_ADMIN_TOKEN": testAdminToken,
		"CONCORD_ADMIN_ORIGIN": "https://staff.example.com", "CONCORD_ADMIN_ROSTER_FILE": roster,
		"CONCORD_ADMIN_INGRESS_TOKEN": testIngressToken, "CONCORD_ADMIN_SESSION_KEY": testSessionKey,
	}
	for name, value := range override {
		env[name] = value
	}
	return env
}

func TestAdminConfigValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		override map[string]string
		wantVar  string
	}{
		{"valid", nil, ""},
		{"core url without scheme", map[string]string{"CONCORD_CORE_URL": "core:8080"}, "CORE_URL"},
		{"public url without scheme", map[string]string{"CONCORD_MCP_PUBLIC_URL": "staff.example.com"}, "MCP_PUBLIC_URL"},
		{"public url with a path", map[string]string{"CONCORD_MCP_PUBLIC_URL": "https://staff.example.com/mcp"}, "MCP_PUBLIC_URL"},
		{"http public url in prod", map[string]string{"CONCORD_MCP_PUBLIC_URL": "http://staff.example.com", "CONCORD_ENV": "prod"}, "MCP_PUBLIC_URL"},
		{"short admin token", map[string]string{"CONCORD_ADMIN_TOKEN": "short"}, "ADMIN_TOKEN"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var cfg adminConfig
			err := config.Load(&cfg, config.WithEnvironment(adminEnv(t, tt.override)))
			if tt.wantVar == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, config.ErrInvalid)
			assert.Contains(t, err.Error(), tt.wantVar)
			assert.NotContains(t, err.Error(), testAdminToken, "secrets never appear in errors")
		})
	}
}

func TestRunAdminReportsAConfigurationError(t *testing.T) {
	t.Parallel()
	env := adminEnv(t, map[string]string{"CONCORD_CORE_URL": "core:8080"})
	assert.Equal(t, service.ExitConfigError, run(t.Context(), []string{"--role=admin"}, env))
}

func TestRunAdminStartsAndStopsCleanly(t *testing.T) {
	t.Parallel()
	// Literal loopback addresses (no DNS lookup of localhost, which timed out
	// on a CI runner) and a stop only once the server answers, never on a
	// timer.
	publicAddr, adminAddr := freeLoopbackAddr(t), freeLoopbackAddr(t)
	env := adminEnv(t, map[string]string{
		"CONCORD_ENV": "dev", "CONCORD_HTTP_ADDR": publicAddr, "CONCORD_ADMIN_ADDR": adminAddr,
		"CONCORD_SHUTDOWN_DRAIN_DELAY": "0s",
	})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	exited := make(chan int, 1)
	go func() { exited <- run(ctx, []string{"--role=admin"}, env) }()

	require.Eventually(t, func() bool {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+adminAddr+"/livez", http.NoBody)
		if err != nil {
			return false
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			return false
		}
		_ = response.Body.Close()
		return response.StatusCode == http.StatusOK
	}, 10*time.Second, 10*time.Millisecond, "the staff MCP server starts")
	stop()
	assert.Equal(t, service.ExitOK, <-exited, "it shuts down cleanly")
}

// freeLoopbackAddr returns a 127.0.0.1 address with a port that was free a
// moment ago.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	return addr
}

func TestSetupAdminServesOnlyTheStaffMCPEndpoint(t *testing.T) {
	t.Parallel()
	var cfg adminConfig
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(adminEnv(t, map[string]string{
		"CONCORD_MCP_ALLOWED_ORIGINS": " https://staff.example.com , ,",
	}))))
	provider, err := telemetry.Setup(t.Context(), telemetry.Config{ServiceName: "concord-test", ServiceVersion: "v0", Environment: "dev"})
	require.NoError(t, err)
	deps := service.Deps{Logger: logging.Discard(), Telemetry: provider}

	handler, err := setupAdmin(cfg)(context.Background(), deps)
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader("{}")))
	assert.Equal(t, http.StatusUnauthorized, recorder.Code, "no Zero Trust identity: refused")

	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/tools/invoke", http.NoBody))
	assert.Equal(t, http.StatusNotFound, recorder.Code, "the staff server has no tool-calling REST")

	cfg.RosterFile = filepath.Join(t.TempDir(), "missing.json")
	_, err = setupAdmin(cfg)(context.Background(), deps)
	require.ErrorIs(t, err, staff.ErrRoster, "an unreadable roster fails the start")
}
