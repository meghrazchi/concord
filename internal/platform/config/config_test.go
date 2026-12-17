package config_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/config"
)

type svcConfig struct {
	config.Base
	Workers int    `env:"WORKERS" envDefault:"4"`
	Token   string `env:"TOKEN,required"`
	Nested  nested `envPrefix:"NESTED_"`
}

type nested struct {
	Timeout time.Duration `env:"TIMEOUT" envDefault:"1s"`
}

func (n *nested) Validate() error {
	if n.Timeout > time.Hour {
		return config.Invalid("NESTED_TIMEOUT", "must be at most 1h")
	}
	return nil
}

func (c *svcConfig) Validate() error {
	if c.Workers < 1 {
		return config.Invalid("WORKERS", "must be at least 1")
	}
	return nil
}

func baseEnv() map[string]string {
	return map[string]string{"CONCORD_SERVICE_NAME": "concord-test", "CONCORD_TOKEN": "x"}
}

func TestLoadDefaults(t *testing.T) {
	t.Parallel()
	var cfg svcConfig
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(baseEnv())))
	assert.Equal(t, config.EnvDev, cfg.Env)
	assert.Equal(t, "concord-test", cfg.ServiceName)
	assert.Equal(t, slog.LevelInfo, cfg.LogLevel)
	assert.Equal(t, ":8080", cfg.HTTPAddr)
	assert.Equal(t, ":9090", cfg.AdminAddr)
	assert.Empty(t, cfg.OTLPEndpoint)
	assert.Equal(t, config.OTLPGRPC, cfg.OTLPProtocol)
	assert.Equal(t, 5*time.Second, cfg.ShutdownDrainDelay)
	assert.Equal(t, 30*time.Second, cfg.ShutdownTimeout)
	assert.Equal(t, 4, cfg.Workers)
	assert.Equal(t, time.Second, cfg.Nested.Timeout)
}

func TestLoadOverridesAndDefaults(t *testing.T) {
	t.Parallel()
	env := map[string]string{
		"CONCORD_TOKEN":                "x",
		"CONCORD_ENV":                  "prod",
		"CONCORD_LOG_LEVEL":            "debug",
		"CONCORD_HTTP_ADDR":            "127.0.0.1:1",
		"CONCORD_ADMIN_ADDR":           "127.0.0.1:2",
		"CONCORD_OTLP_ENDPOINT":        "https://collector:4318",
		"CONCORD_OTLP_PROTOCOL":        "http/protobuf",
		"CONCORD_SHUTDOWN_DRAIN_DELAY": "0s",
		"CONCORD_SHUTDOWN_TIMEOUT":     "10s",
		"CONCORD_NESTED_TIMEOUT":       "2s",
	}
	var cfg svcConfig
	err := config.Load(&cfg, config.WithEnvironment(env),
		config.WithDefaults(map[string]string{"SERVICE_NAME": "concord-api", "WORKERS": "8"}),
		config.WithDefaults(map[string]string{"ENV": "staging"}))
	require.NoError(t, err)
	assert.Equal(t, "concord-api", cfg.ServiceName, "binary default applies when unset")
	assert.Equal(t, config.EnvProd, cfg.Env, "explicit variable beats binary default")
	assert.Equal(t, slog.LevelDebug, cfg.LogLevel)
	assert.Equal(t, 8, cfg.Workers)
	assert.Equal(t, config.OTLPHTTP, cfg.OTLPProtocol)
	assert.Equal(t, 2*time.Second, cfg.Nested.Timeout)
	assert.Equal(t, time.Duration(0), cfg.ShutdownDrainDelay)
}

func TestLoadFromProcessEnvironment(t *testing.T) {
	t.Setenv("CONCORD_SERVICE_NAME", "from-env")
	t.Setenv("CONCORD_TOKEN", "x")
	var cfg svcConfig
	require.NoError(t, config.Load(&cfg))
	assert.Equal(t, "from-env", cfg.ServiceName)
}

func TestLoadErrorsNameTheVariable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		set  map[string]string
		del  []string
		want []string
	}{
		{name: "required missing", del: []string{"CONCORD_TOKEN"}, want: []string{"CONCORD_TOKEN"}},
		{name: "bad env", set: map[string]string{"CONCORD_ENV": "qa"}, want: []string{"CONCORD_ENV", "dev, staging, prod"}},
		{name: "bad protocol", set: map[string]string{"CONCORD_OTLP_PROTOCOL": "udp"}, want: []string{"CONCORD_OTLP_PROTOCOL"}},
		{name: "bad duration", set: map[string]string{"CONCORD_SHUTDOWN_TIMEOUT": "soon"}, want: []string{"CONCORD_SHUTDOWN_TIMEOUT"}},
		{name: "bad nested duration", set: map[string]string{"CONCORD_NESTED_TIMEOUT": "x"}, want: []string{"CONCORD_NESTED_TIMEOUT"}},
		{name: "bad int", set: map[string]string{"CONCORD_WORKERS": "many"}, want: []string{"CONCORD_WORKERS"}},
		{name: "bad level", set: map[string]string{"CONCORD_LOG_LEVEL": "loud"}, want: []string{"CONCORD_LOG_LEVEL"}},
		{name: "empty service", del: []string{"CONCORD_SERVICE_NAME"}, want: []string{"CONCORD_SERVICE_NAME"}},
		{name: "bad http addr", set: map[string]string{"CONCORD_HTTP_ADDR": "8080"}, want: []string{"CONCORD_HTTP_ADDR"}},
		{name: "bad admin addr", set: map[string]string{"CONCORD_ADMIN_ADDR": "x"}, want: []string{"CONCORD_ADMIN_ADDR"}},
		{name: "same addrs", set: map[string]string{"CONCORD_ADMIN_ADDR": ":8080"}, want: []string{"CONCORD_ADMIN_ADDR"}},
		{name: "http otlp needs url", set: map[string]string{"CONCORD_OTLP_ENDPOINT": "collector:4318", "CONCORD_OTLP_PROTOCOL": "http/protobuf"}, want: []string{"CONCORD_OTLP_ENDPOINT"}},
		{name: "grpc otlp needs host port", set: map[string]string{"CONCORD_OTLP_ENDPOINT": "http://collector"}, want: []string{"CONCORD_OTLP_ENDPOINT"}},
		{name: "insecure in prod", set: map[string]string{"CONCORD_ENV": "prod", "CONCORD_OTLP_INSECURE": "true"}, want: []string{"CONCORD_OTLP_INSECURE"}},
		{name: "negative drain", set: map[string]string{"CONCORD_SHUTDOWN_DRAIN_DELAY": "-1s"}, want: []string{"CONCORD_SHUTDOWN_DRAIN_DELAY"}},
		{name: "zero timeout", set: map[string]string{"CONCORD_SHUTDOWN_TIMEOUT": "0s"}, want: []string{"CONCORD_SHUTDOWN_TIMEOUT"}},
		{name: "service validator", set: map[string]string{"CONCORD_WORKERS": "0"}, want: []string{"CONCORD_WORKERS"}},
		{name: "nested validator", set: map[string]string{"CONCORD_NESTED_TIMEOUT": "2h"}, want: []string{"CONCORD_NESTED_TIMEOUT"}},
		{
			name: "several at once",
			set:  map[string]string{"CONCORD_WORKERS": "0", "CONCORD_HTTP_ADDR": "x"},
			want: []string{"CONCORD_WORKERS", "CONCORD_HTTP_ADDR"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := baseEnv()
			for k, v := range tc.set {
				env[k] = v
			}
			for _, k := range tc.del {
				delete(env, k)
			}
			var cfg svcConfig
			err := config.Load(&cfg, config.WithEnvironment(env))
			require.Error(t, err)
			require.ErrorIs(t, err, config.ErrInvalid)
			for _, w := range tc.want {
				assert.Contains(t, err.Error(), w)
			}
		})
	}
}

func TestFieldError(t *testing.T) {
	t.Parallel()
	err := config.Invalid("X", "bad")
	var fe *config.FieldError
	require.ErrorAs(t, err, &fe)
	assert.Equal(t, "CONCORD_X", fe.Var)
	assert.Equal(t, "CONCORD_X: bad", err.Error())
}

func TestLoadRejectsNonStruct(t *testing.T) {
	t.Parallel()
	var n int
	err := config.Load(&n, config.WithEnvironment(map[string]string{}))
	require.ErrorIs(t, err, config.ErrInvalid)
}

type ptrConfig struct {
	Inner *nested `envPrefix:"INNER_"`
	plain nested
}

func TestValidateWalksPointersAndSkipsUnexported(t *testing.T) {
	t.Parallel()
	cfg := ptrConfig{Inner: &nested{}}
	err := config.Load(&cfg, config.WithEnvironment(map[string]string{"CONCORD_INNER_TIMEOUT": "3h"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CONCORD_NESTED_TIMEOUT", "validator message names its key")
	assert.Equal(t, time.Duration(0), cfg.plain.Timeout)

	var nilPtr ptrConfig
	require.NoError(t, config.Load(&nilPtr, config.WithEnvironment(map[string]string{})))
}

func TestTheSamePortZeroAddressIsAllowedTwice(t *testing.T) {
	t.Parallel()
	env := baseEnv()
	env["CONCORD_HTTP_ADDR"], env["CONCORD_ADMIN_ADDR"] = "127.0.0.1:0", "127.0.0.1:0"
	var cfg svcConfig
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(env)), "two port-0 listeners never collide")
}
