package app_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
)

func load(t *testing.T, env map[string]string) (app.Config, error) {
	t.Helper()
	full := map[string]string{"CONCORD_SERVICE_NAME": "concord-core"}
	for k, v := range env {
		full[k] = v
	}
	var cfg app.Config
	err := config.Load(&cfg, config.WithEnvironment(full))
	return cfg, err
}

func TestConfigDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := load(t, nil)
	require.NoError(t, err)
	assert.Equal(t, "memory", cfg.StoreDriver)
	assert.Empty(t, cfg.DispatchDriver)
	assert.Empty(t, cfg.KeysDriver)
}

func TestConfigValidation(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"unknown store":       {map[string]string{"CONCORD_STORE_DRIVER": "mysql"}, "CONCORD_STORE_DRIVER"},
		"memory in prod":      {map[string]string{"CONCORD_ENV": "prod"}, "not allowed when CONCORD_ENV=prod"},
		"unknown dispatch":    {map[string]string{"CONCORD_DISPATCH_DRIVER": "kafka"}, "CONCORD_DISPATCH_DRIVER"},
		"unknown keys driver": {map[string]string{"CONCORD_KEYS_DRIVER": "vault"}, "CONCORD_KEYS_DRIVER"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := load(t, tc.env)
			require.ErrorIs(t, err, config.ErrInvalid)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
	_, err := load(t, map[string]string{"CONCORD_ENV": "prod", "CONCORD_STORE_DRIVER": "postgres"})
	require.NoError(t, err, "postgres is a valid name in prod")
}

func TestBuildMemory(t *testing.T) {
	t.Parallel()
	d, err := app.Build(t.Context(), app.Config{StoreDriver: "memory"})
	require.NoError(t, err)
	require.NotNil(t, d.Stores.Organizations)
	require.NotNil(t, d.Stores.Credentials)
	require.NotNil(t, d.Stores.Domains)
	require.NotNil(t, d.Stores.Suppressions)
	require.NotNil(t, d.Stores.Messages)
	require.NotNil(t, d.Stores.Idempotency)
	require.NotNil(t, d.Stores.Audit)
	require.NotNil(t, d.Stores.Outbox)
	require.NotNil(t, d.Tx)
	require.NoError(t, d.StorePinger.Ping(t.Context()))
	assert.Nil(t, d.Dispatcher)
	assert.Nil(t, d.Keys)
	require.NoError(t, d.Close(t.Context()))
}

func TestBuildErrors(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		cfg         app.Config
		unavailable bool
		want        string
	}{
		"postgres not yet":   {app.Config{StoreDriver: "postgres"}, true, "CONCORD_STORE_DRIVER=postgres"},
		"unknown store":      {app.Config{StoreDriver: "x"}, false, "CONCORD_STORE_DRIVER"},
		"nats not yet":       {app.Config{StoreDriver: "memory", DispatchDriver: "nats"}, true, "CONCORD_DISPATCH_DRIVER=nats"},
		"inline not yet":     {app.Config{StoreDriver: "memory", DispatchDriver: "inline"}, true, "CONCORD_DISPATCH_DRIVER=inline"},
		"unknown dispatch":   {app.Config{StoreDriver: "memory", DispatchDriver: "x"}, false, "CONCORD_DISPATCH_DRIVER"},
		"openbao not yet":    {app.Config{StoreDriver: "memory", KeysDriver: "openbao"}, true, "CONCORD_KEYS_DRIVER=openbao"},
		"local keys not yet": {app.Config{StoreDriver: "memory", KeysDriver: "local"}, true, "CONCORD_KEYS_DRIVER=local"},
		"unknown keys":       {app.Config{StoreDriver: "memory", KeysDriver: "x"}, false, "CONCORD_KEYS_DRIVER"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := app.Build(t.Context(), tc.cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			if tc.unavailable {
				require.ErrorIs(t, err, app.ErrDriverUnavailable)
			} else {
				require.NotErrorIs(t, err, app.ErrDriverUnavailable)
			}
		})
	}
}

func baseEnv() map[string]string {
	return map[string]string{
		"CONCORD_HTTP_ADDR":            "localhost:0",
		"CONCORD_ADMIN_ADDR":           "127.0.0.1:0",
		"CONCORD_SHUTDOWN_DRAIN_DELAY": "0s",
	}
}

func TestMainRunsCoreWithStoreReadiness(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	admin := make(chan net.Addr, 1)
	var logs bytes.Buffer
	code := make(chan int, 1)
	go func() {
		code <- app.Main(ctx, app.Options{Program: service.Program{
			Environ: baseEnv(), Stdout: &logs,
			OnListening: func(_, a net.Addr) { admin <- a },
		}})
	}()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+(<-admin).String()+"/readyz", http.NoBody)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(body), `"store":"ok"`)
	cancel()
	assert.Equal(t, service.ExitOK, <-code)
	assert.Contains(t, logs.String(), `"service":"concord-core"`)
	assert.Contains(t, logs.String(), `"store_driver":"memory"`)
}

func TestMainConfigAndBuildErrors(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer
	env := baseEnv()
	env["CONCORD_STORE_DRIVER"] = "mysql"
	code := app.Main(t.Context(), app.Options{Program: service.Program{Environ: env, Stderr: &stderr}})
	assert.Equal(t, service.ExitConfigError, code)
	assert.Contains(t, stderr.String(), "concord-core: ")
	assert.Contains(t, stderr.String(), "CONCORD_STORE_DRIVER")

	env = baseEnv()
	env["CONCORD_STORE_DRIVER"] = "postgres"
	code = app.Main(t.Context(), app.Options{Program: service.Program{Environ: env, Stdout: io.Discard}})
	assert.Equal(t, service.ExitRuntime, code)
}
