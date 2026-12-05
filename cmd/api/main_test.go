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
	assert.Equal(t, service.ExitConfigError, run(context.Background(), map[string]string{}))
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
