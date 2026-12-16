package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/staff"
)

// Fixture secrets: 40 repeated characters, never real values.
var (
	testAdminToken   = strings.Repeat("a", 40)
	testIngressToken = strings.Repeat("i", 40)
	testSessionKey   = strings.Repeat("s", 40)
)

func adminEnv(t *testing.T, override map[string]string) map[string]string {
	t.Helper()
	roster := filepath.Join(t.TempDir(), "roster.json")
	require.NoError(t, os.WriteFile(roster, []byte(`{"staff":[{"id":"stf-ada","subject":"ada@corp.test","role":"admin"}]}`), 0o600))
	env := map[string]string{
		"CONCORD_CORE_URL": "http://core:8080", "CONCORD_SERVICE_NAME": "x", "CONCORD_ADMIN_TOKEN": testAdminToken,
		"CONCORD_ADMIN_ORIGIN": "https://staff.example.com", "CONCORD_ADMIN_ROSTER_FILE": roster,
		"CONCORD_ADMIN_INGRESS_TOKEN": testIngressToken, "CONCORD_ADMIN_SESSION_KEY": testSessionKey,
	}
	for k, v := range override {
		env[k] = v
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
		{"core url", map[string]string{"CONCORD_CORE_URL": "core:8080"}, "CORE_URL"},
		{"short admin token", map[string]string{"CONCORD_ADMIN_TOKEN": "short"}, "ADMIN_TOKEN"},
		{"short ingress token", map[string]string{"CONCORD_ADMIN_INGRESS_TOKEN": "short"}, "ADMIN_INGRESS_TOKEN"},
		{"short session key", map[string]string{"CONCORD_ADMIN_SESSION_KEY": "short"}, "ADMIN_SESSION_KEY"},
		{"reused ingress token", map[string]string{"CONCORD_ADMIN_INGRESS_TOKEN": testAdminToken}, "ADMIN_INGRESS_TOKEN"},
		{"reused session key", map[string]string{"CONCORD_ADMIN_SESSION_KEY": testAdminToken}, "ADMIN_SESSION_KEY"},
		{"origin with path", map[string]string{"CONCORD_ADMIN_ORIGIN": "https://staff.example.com/x"}, "ADMIN_ORIGIN"},
		{"http origin in prod", map[string]string{"CONCORD_ADMIN_ORIGIN": "http://staff.example.com", "CONCORD_ENV": "prod"}, "ADMIN_ORIGIN"},
		{"session too long", map[string]string{"CONCORD_ADMIN_SESSION_TTL": "48h"}, "ADMIN_SESSION_TTL"},
		{"session too short", map[string]string{"CONCORD_ADMIN_SESSION_TTL": "5s"}, "ADMIN_SESSION_TTL"},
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

func TestSetupAdminServesTheStaffAPI(t *testing.T) {
	t.Parallel()
	var cfg adminConfig
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(adminEnv(t, nil))))
	handler, err := setupAdmin(cfg)(context.Background(), service.Deps{Logger: logging.Discard()})
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/admin/v1/session", http.NoBody))
	assert.Equal(t, http.StatusUnauthorized, recorder.Code, "no Zero Trust identity: refused")

	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/openapi.json", http.NoBody))
	assert.Equal(t, http.StatusNotFound, recorder.Code, "the admin role serves no customer API")

	cfg.RosterFile = filepath.Join(t.TempDir(), "missing.json")
	_, err = setupAdmin(cfg)(context.Background(), service.Deps{Logger: logging.Discard()})
	require.ErrorIs(t, err, staff.ErrRoster, "an unreadable roster fails the start")
}
