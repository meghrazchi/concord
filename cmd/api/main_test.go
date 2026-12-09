package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/service"
)

func TestConfigRequiresCoreURL(t *testing.T) {
	t.Parallel()
	var cfg apiConfig
	err := config.Load(&cfg, config.WithEnvironment(map[string]string{}))
	require.ErrorIs(t, err, config.ErrInvalid)
	assert.Contains(t, err.Error(), "CONCORD_CORE_URL")

	err = config.Load(&cfg, config.WithEnvironment(map[string]string{"CONCORD_CORE_URL": "core:8080"}))
	require.ErrorIs(t, err, config.ErrInvalid)

	require.NoError(t, config.Load(&cfg, config.WithEnvironment(map[string]string{"CONCORD_CORE_URL": "http://core:8080", "CONCORD_SERVICE_NAME": "x"})))
	assert.Equal(t, "http://core:8080", cfg.CoreURL)
}

func TestRunConfigError(t *testing.T) {
	t.Parallel()
	assert.Equal(t, service.ExitConfigError, run(context.Background(), nil, map[string]string{}))
}

func TestSetupServesOpenAPI(t *testing.T) {
	t.Parallel()
	h, err := setup(apiConfig{CoreURL: "http://core:8080"})(context.Background(), service.Deps{Logger: logging.Discard()})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/openapi.json", http.NoBody))
	assert.Equal(t, http.StatusOK, w.Code)

	_, err = setup(apiConfig{CoreURL: "bad"})(context.Background(), service.Deps{})
	assert.Error(t, err)
}

func TestSetupMountsTools(t *testing.T) {
	t.Parallel()
	h, err := setup(apiConfig{CoreURL: "http://core:8080"})(context.Background(), service.Deps{Logger: logging.Discard()})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/tools", http.NoBody))
	assert.Equal(t, http.StatusUnauthorized, w.Code, "the tools handler answers and requires a key")
}

func TestConsoleConfig(t *testing.T) {
	t.Parallel()
	base := func(kv ...string) map[string]string {
		m := map[string]string{"CONCORD_CORE_URL": "http://core:8080", "CONCORD_SERVICE_NAME": "x"}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	token := "console-service-token-0123456789abcdef"
	for name, env := range map[string]map[string]string{
		"short token": base("CONCORD_CONSOLE_TOKEN", "short", "CONCORD_CONSOLE_ORIGIN", "https://c.example"),
		"no origin":   base("CONCORD_CONSOLE_TOKEN", token),
		"path":        base("CONCORD_CONSOLE_TOKEN", token, "CONCORD_CONSOLE_ORIGIN", "https://c.example/app"),
		"prod http":   base("CONCORD_CONSOLE_TOKEN", token, "CONCORD_CONSOLE_ORIGIN", "http://c.example", "CONCORD_ENV", "prod"),
		"oauth alone": base("CONCORD_OAUTH_ENABLED", "true"),
	} {
		var cfg apiConfig
		err := config.Load(&cfg, config.WithEnvironment(env))
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), token, "%s: the token is never echoed", name)
	}
	var cfg apiConfig
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(base("CONCORD_CONSOLE_TOKEN", token, "CONCORD_CONSOLE_ORIGIN", "http://localhost:8080"))))
	handler, err := setup(cfg)(context.Background(), service.Deps{Logger: logging.Discard()})
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/console/v1/session", http.NoBody))
	assert.Equal(t, http.StatusUnauthorized, recorder.Code, "the console answers and requires a session")
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/.well-known/oauth-authorization-server", http.NoBody))
	assert.Equal(t, http.StatusNotFound, recorder.Code, "OAuth is off by default")

	require.NoError(t, config.Load(&cfg, config.WithEnvironment(base("CONCORD_CONSOLE_TOKEN", token,
		"CONCORD_CONSOLE_ORIGIN", "http://localhost:8080", "CONCORD_OAUTH_ENABLED", "true"))))
	handler, err = setup(cfg)(context.Background(), service.Deps{Logger: logging.Discard()})
	require.NoError(t, err)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/.well-known/oauth-authorization-server", http.NoBody))
	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Contains(t, recorder.Body.String(), `"issuer":"http://localhost:8080"`)
}

func TestTrustedProxiesConfig(t *testing.T) {
	t.Parallel()
	env := func(kv ...string) map[string]string {
		m := map[string]string{"CONCORD_CORE_URL": "http://core:8080", "CONCORD_SERVICE_NAME": "x"}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	for name, e := range map[string]map[string]string{
		"prod without proxies": env("CONCORD_ENV", "prod"),
		"malformed":            env("CONCORD_TRUSTED_PROXIES", "10.0.0.0/8, not-an-address"),
	} {
		var cfg apiConfig
		err := config.Load(&cfg, config.WithEnvironment(e))
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "CONCORD_TRUSTED_PROXIES", name)
	}
	var cfg apiConfig
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(env("CONCORD_ENV", "prod", "CONCORD_TRUSTED_PROXIES", "10.0.0.0/8,192.0.2.10"))))
	_, err := setup(cfg)(context.Background(), service.Deps{Logger: logging.Discard()})
	require.NoError(t, err)
}
