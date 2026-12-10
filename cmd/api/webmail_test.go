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

func TestWebmailConfig(t *testing.T) {
	t.Parallel()
	secret := "webmail-master-secret-0123456789"
	base := func(kv ...string) map[string]string {
		m := map[string]string{"CONCORD_CORE_URL": "http://core:8080", "CONCORD_SERVICE_NAME": "x"}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	complete := []string{
		"CONCORD_WEBMAIL_STALWART_URL", "http://stalwart:8080", "CONCORD_WEBMAIL_MASTER_USER", "concord-webmail",
		"CONCORD_WEBMAIL_MASTER_SECRET", secret, "CONCORD_WEBMAIL_PUBLIC_URL", "http://localhost:8080",
	}
	with := func(overrides ...string) map[string]string {
		return base(append(append([]string{}, complete...), overrides...)...)
	}
	for name, env := range map[string]map[string]string{
		"user without url":   base("CONCORD_WEBMAIL_MASTER_USER", "concord-webmail"),
		"secret without url": base("CONCORD_WEBMAIL_MASTER_SECRET", secret),
		"public without url": base("CONCORD_WEBMAIL_PUBLIC_URL", "http://localhost:8080"),
		"bad url":            with("CONCORD_WEBMAIL_STALWART_URL", "stalwart:8080"),
		"credentials in url": with("CONCORD_WEBMAIL_STALWART_URL", "http://u:p@stalwart:8080"),
		"no user":            with("CONCORD_WEBMAIL_MASTER_USER", ""),
		"user with percent":  with("CONCORD_WEBMAIL_MASTER_USER", "a%b"),
		"short secret":       with("CONCORD_WEBMAIL_MASTER_SECRET", "short"),
		"public with path":   with("CONCORD_WEBMAIL_PUBLIC_URL", "http://localhost:8080/x"),
		"no public url":      with("CONCORD_WEBMAIL_PUBLIC_URL", ""),
		"plain http in prod": with("CONCORD_ENV", "prod", "CONCORD_TRUSTED_PROXIES", "10.0.0.0/8"),
	} {
		var cfg apiConfig
		err := config.Load(&cfg, config.WithEnvironment(env))
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), secret, "%s: the secret is never echoed", name)
	}

	var off apiConfig
	require.NoError(t, config.Load(&off, config.WithEnvironment(base())))
	assert.Nil(t, off.webmailOptions(service.Deps{}))

	var cfg apiConfig
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(with())))
	handler, err := setup(cfg)(context.Background(), service.Deps{Logger: logging.Discard()})
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/jmap/session", http.NoBody))
	assert.Equal(t, http.StatusUnauthorized, recorder.Code, "the proxy answers and requires a mailbox sign-in")
	assert.Contains(t, recorder.Header().Get("WWW-Authenticate"), "Basic")
}
