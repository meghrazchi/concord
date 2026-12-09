package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/health"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/server"
	"github.com/meghrazchi/concord/internal/platform/service"
)

const testEdgeToken = "edge-service-token-0123456789abcdef"

func TestParseRole(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		args []string
		want string
		ok   bool
	}{
		"default":    {nil, roleAPI, true},
		"api":        {[]string{"--role=api"}, roleAPI, true},
		"edge":       {[]string{"--role=edge"}, roleEdge, true},
		"edge split": {[]string{"-role", "edge"}, roleEdge, true},
		"unknown":    {[]string{"--role=worker"}, "", false},
		"bad flag":   {[]string{"--nope"}, "", false},
		"extra arg":  {[]string{"--role=edge", "x"}, "", false},
	} {
		got, err := parseRole(tc.args)
		if !tc.ok {
			require.ErrorIs(t, err, errUsage, name)
			continue
		}
		require.NoError(t, err, name)
		assert.Equal(t, tc.want, got, name)
	}
}

func TestRunRoleErrors(t *testing.T) {
	t.Parallel()
	assert.Equal(t, service.ExitConfigError, run(context.Background(), []string{"--role=nope"}, map[string]string{}))
	assert.Equal(t, service.ExitConfigError, run(context.Background(), []string{"--role=edge"}, map[string]string{}),
		"the edge role requires its own variables")
}

func TestEdgeConfig(t *testing.T) {
	t.Parallel()
	base := func(kv ...string) map[string]string {
		m := map[string]string{"CONCORD_CORE_URL": "http://core:8080", "CONCORD_EDGE_TOKEN": testEdgeToken, "CONCORD_SERVICE_NAME": "concord-edge"}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	for name, env := range map[string]map[string]string{
		"no core":          {"CONCORD_EDGE_TOKEN": testEdgeToken},
		"bad core":         base("CONCORD_CORE_URL", "core:8080"),
		"no token":         {"CONCORD_CORE_URL": "http://core:8080"},
		"short token":      base("CONCORD_EDGE_TOKEN", "short"),
		"relative base":    base("CONCORD_UNSUBSCRIBE_BASE_URL", "unsub.example.com"),
		"base with path":   base("CONCORD_UNSUBSCRIBE_BASE_URL", "https://unsub.example.com/x"),
		"base ftp":         base("CONCORD_UNSUBSCRIBE_BASE_URL", "ftp://unsub.example.com"),
		"prod http base":   base("CONCORD_ENV", "prod", "CONCORD_TRUSTED_PROXIES", "10.0.0.0/8", "CONCORD_UNSUBSCRIBE_BASE_URL", "http://unsub.example.com"),
		"bad proxies":      base("CONCORD_TRUSTED_PROXIES", "not-an-ip"),
		"prod no proxies":  base("CONCORD_ENV", "prod", "CONCORD_UNSUBSCRIBE_BASE_URL", "https://unsub.example.com"),
		"token not echoed": base("CONCORD_CORE_URL", "bad", "CONCORD_EDGE_TOKEN", testEdgeToken),
		"prod no valkey":   base("CONCORD_ENV", "prod", "CONCORD_TRUSTED_PROXIES", "10.0.0.0/8"),
		"prod plain valkey": base("CONCORD_ENV", "prod", "CONCORD_TRUSTED_PROXIES", "10.0.0.0/8",
			"CONCORD_VALKEY_URL", "valkey://:"+testValkeyPassword+"@valkey:6379"),
		"prod valkey no password": base("CONCORD_ENV", "prod", "CONCORD_TRUSTED_PROXIES", "10.0.0.0/8",
			"CONCORD_VALKEY_URL", "valkeys://valkey:6379"),
		"bad valkey":      base("CONCORD_VALKEY_URL", "http://:"+testValkeyPassword+"@valkey"),
		"sentinel valkey": base("CONCORD_VALKEY_URL", "valkey://:"+testValkeyPassword+"@valkey?master_set=m"),
		"valkey pool":     base("CONCORD_VALKEY_URL", "valkey://valkey", "CONCORD_VALKEY_POOL_SIZE", "0"),
		"valkey timeout":  base("CONCORD_VALKEY_URL", "valkey://valkey", "CONCORD_VALKEY_TIMEOUT", "0s"),
	} {
		var cfg edgeConfig
		err := config.Load(&cfg, config.WithEnvironment(env))
		require.ErrorIs(t, err, config.ErrInvalid, name)
		assert.NotContains(t, err.Error(), testEdgeToken, "%s: the token is never echoed", name)
		assert.NotContains(t, err.Error(), testValkeyPassword, "%s: the Valkey password is never echoed", name)
	}

	var cfg edgeConfig
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(base(
		"CONCORD_ENV", "prod", "CONCORD_TRUSTED_PROXIES", "10.0.0.0/8", "CONCORD_UNSUBSCRIBE_BASE_URL", "https://unsub.example.com/",
		"CONCORD_VALKEY_URL", "valkeys://:"+testValkeyPassword+"@valkey:6380"))))
	host, err := cfg.unsubscribeHost()
	require.NoError(t, err)
	assert.Equal(t, "unsub.example.com", host)
}

// testValkeyPassword is an obviously synthetic Valkey password.
const testValkeyPassword = "edge-valkey-test-only" // gitleaks:allow

func TestSetupEdgeWithSharedLimiter(t *testing.T) {
	t.Parallel()
	redisServer := miniredis.RunT(t)
	checker := health.New(time.Second)
	var hooks []server.Hook
	cfg := edgeConfig{
		CoreURL: "http://core:8080", EdgeToken: testEdgeToken, ValkeyURL: "valkey://" + redisServer.Addr(),
		ValkeyPoolSize: 1, ValkeyTimeout: 5 * time.Second, ValkeyDialTimeout: 5 * time.Second,
	}
	h, err := setupEdge(cfg)(context.Background(), service.Deps{
		Logger: logging.Discard(), Health: checker, OnShutdown: func(f server.Hook) { hooks = append(hooks, f) },
	})
	require.NoError(t, err)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/.well-known/mta-sts.txt", http.NoBody)
	r.Host, r.RemoteAddr = "unknown.example", "198.51.100.7:4000"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.NotEmpty(t, redisServer.Keys(), "the request was counted in Valkey")
	require.Len(t, hooks, 1)
	require.NoError(t, hooks[0](t.Context()))

	bad := cfg
	bad.ValkeyPoolSize = 0
	_, err = setupEdge(bad)(context.Background(), service.Deps{Logger: logging.Discard()})
	require.Error(t, err)
}

func TestSetupEdge(t *testing.T) {
	t.Parallel()
	cfg := edgeConfig{CoreURL: "http://core:8080", EdgeToken: testEdgeToken, UnsubscribeBaseURL: "http://unsub.localhost:8080"}
	h, err := setupEdge(cfg)(context.Background(), service.Deps{Logger: logging.Discard()})
	require.NoError(t, err)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/openapi.json", http.NoBody)
	r.Host = "unsub.localhost:8080"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	assert.Equal(t, http.StatusNotFound, w.Code, "the edge serves none of the API")

	for name, bad := range map[string]edgeConfig{
		"proxies": {CoreURL: "http://core:8080", EdgeToken: testEdgeToken, TrustedProxies: "x"},
		"base":    {CoreURL: "http://core:8080", EdgeToken: testEdgeToken, UnsubscribeBaseURL: "::"},
		"core":    {CoreURL: "core", EdgeToken: testEdgeToken},
	} {
		_, err := setupEdge(bad)(context.Background(), service.Deps{Logger: logging.Discard()})
		assert.Error(t, err, name)
	}
}
