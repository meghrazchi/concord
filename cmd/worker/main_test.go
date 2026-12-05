package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/ops/kumoevents"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/service"
)

func TestConfig(t *testing.T) {
	t.Parallel()
	var cfg workerConfig
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(map[string]string{"CONCORD_SERVICE_NAME": "w"})))
	assert.False(t, cfg.Enabled())

	err := config.Load(&cfg, config.WithEnvironment(map[string]string{"CONCORD_KUMO_HOOK_SECRET": "short"}))
	require.ErrorIs(t, err, config.ErrInvalid)
	for _, v := range []string{"CONCORD_KUMO_HOOK_SECRET", "CONCORD_CORE_URL", "CONCORD_SERVICE_TOKEN"} {
		assert.Contains(t, err.Error(), v)
	}
	assert.NotContains(t, err.Error(), "short", "values are never echoed")

	long := strings.Repeat("x", 32)
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(map[string]string{
		"CONCORD_SERVICE_NAME": "w", "CONCORD_KUMO_HOOK_SECRET": long, "CONCORD_CORE_URL": "http://core:8080", "CONCORD_SERVICE_TOKEN": long,
	})))
	assert.True(t, cfg.Enabled())
}

func TestRunConfigError(t *testing.T) {
	t.Parallel()
	assert.Equal(t, service.ExitConfigError, run(context.Background(), map[string]string{"CONCORD_KUMO_HOOK_SECRET": "short"}))
}

func TestSetup(t *testing.T) {
	t.Parallel()
	h, err := setup(workerConfig{})(context.Background(), service.Deps{Logger: logging.Discard()})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, kumoevents.Path, http.NoBody))
	assert.Equal(t, http.StatusNotFound, w.Code, "the hook is off without a secret")

	long := strings.Repeat("x", 32)
	cfg := workerConfig{Config: kumoevents.Config{HookSecret: long, CoreURL: "http://core:8080", ServiceToken: long}}
	h, err = setup(cfg)(context.Background(), service.Deps{Logger: logging.Discard()})
	require.NoError(t, err)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, kumoevents.Path, http.NoBody))
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}
