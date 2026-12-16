package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/edgecert/acmetest"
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
		"admin":      {[]string{"--role=admin"}, roleAdmin, true},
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
	assert.Equal(t, service.ExitConfigError, run(context.Background(), []string{"--role=admin"}, map[string]string{}),
		"the admin role requires its own variables")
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

// testACMEAccountKey returns a fresh ECDSA account key in PEM.
func testACMEAccountKey(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestEdgeTLSConfig(t *testing.T) {
	t.Parallel()
	accountKey := testACMEAccountKey(t)
	base := func(kv ...string) map[string]string {
		m := map[string]string{
			"CONCORD_CORE_URL": "http://core:8080", "CONCORD_EDGE_TOKEN": testEdgeToken, "CONCORD_SERVICE_NAME": "concord-edge",
			"CONCORD_TLS_ADDR": ":8443", "CONCORD_ACME_DIRECTORY_URL": "https://acme.example/directory", "CONCORD_ACME_ACCOUNT_KEY": accountKey,
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	for name, env := range map[string]map[string]string{
		"acme without tls":   {"CONCORD_CORE_URL": "http://core:8080", "CONCORD_EDGE_TOKEN": testEdgeToken, "CONCORD_ACME_DIRECTORY_URL": "https://acme.example/directory"},
		"key without tls":    {"CONCORD_CORE_URL": "http://core:8080", "CONCORD_EDGE_TOKEN": testEdgeToken, "CONCORD_ACME_ACCOUNT_KEY": accountKey},
		"bad address":        base("CONCORD_TLS_ADDR", "8443"),
		"no directory":       base("CONCORD_ACME_DIRECTORY_URL", ""),
		"relative directory": base("CONCORD_ACME_DIRECTORY_URL", "acme.example"),
		"prod http":          base("CONCORD_ENV", "prod", "CONCORD_TRUSTED_PROXIES", "10.0.0.0/8", "CONCORD_VALKEY_URL", "valkeys://:"+testValkeyPassword+"@v:1", "CONCORD_ACME_DIRECTORY_URL", "http://acme.example/d"),
		"no key":             base("CONCORD_ACME_ACCOUNT_KEY", ""),
		"junk key":           base("CONCORD_ACME_ACCOUNT_KEY", "-----BEGIN PRIVATE KEY-----\nnot a key"),
	} {
		var cfg edgeConfig
		err := config.Load(&cfg, config.WithEnvironment(env))
		require.ErrorIs(t, err, config.ErrInvalid, name)
		assert.NotContains(t, err.Error(), "BEGIN", "%s: the account key is never echoed", name)
	}
	var cfg edgeConfig
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(base())))
	assert.Equal(t, ":8443", cfg.TLSAddr)
}

func TestSetupEdgeWithCustomerTLS(t *testing.T) {
	t.Parallel()
	acme := acmetest.New(t)
	var hooks []server.Hook
	cfg := edgeConfig{
		CoreURL: "http://127.0.0.1:1", EdgeToken: testEdgeToken, TLSAddr: "127.0.0.1:0", ACMEDirectoryURL: acme.URL, ACMEAccountKey: testACMEAccountKey(t),
	}
	h, err := setupEdge(cfg)(t.Context(), service.Deps{Logger: logging.Discard(), OnShutdown: func(f server.Hook) { hooks = append(hooks, f) }})
	require.NoError(t, err)

	// The core is unreachable, so no host is authorized: the challenge path
	// answers nothing, and other paths reach the edge's own 404.
	for _, path := range []string{"/.well-known/acme-challenge/token", "/anything"} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
		r.Host = "links.acme.example"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		assert.Equal(t, http.StatusNotFound, w.Code, path)
	}
	require.Len(t, hooks, 1)
	require.NoError(t, hooks[0](t.Context()))

	busy, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = busy.Close() })
	cfg.TLSAddr = busy.Addr().String()
	_, err = setupEdge(cfg)(t.Context(), service.Deps{Logger: logging.Discard()})
	require.Error(t, err, "an address in use is a start-up error")

	cfg.TLSAddr, cfg.ACMEAccountKey = "127.0.0.1:0", "junk"
	_, err = setupEdge(cfg)(t.Context(), service.Deps{Logger: logging.Discard()})
	require.Error(t, err)
}
