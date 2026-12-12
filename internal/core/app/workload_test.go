package app_test

import (
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// prodEnv is a valid production configuration except for what a test adds.
func prodEnv(extra map[string]string) map[string]string {
	env := map[string]string{
		"CONCORD_ENV": "prod", "CONCORD_STORE_DRIVER": "postgres", "CONCORD_DATABASE_URL": "postgres://concord_app@db.internal:5432/concord",
		"CONCORD_RATELIMIT_DRIVER": "valkey", "CONCORD_VALKEY_URL": "valkeys://concord:pw@valkey.internal:6380",
		"CONCORD_INVALIDATION_DRIVER": "nats", "CONCORD_NATS_URL": "nats://concord:pw@nats.internal:4222",
		"CONCORD_KEYS_DRIVER": "transit", "CONCORD_KEYS_TRANSIT_ADDR": "https://openbao:8200",
		"CONCORD_KEYS_TRANSIT_KEY_NAME": "k", "CONCORD_KEYS_TRANSIT_AUTH_ROLE": "r",
		"CONCORD_BLOB_DRIVER": "postgres",
	}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

func TestWorkloadIdentityDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := load(t, nil)
	require.NoError(t, err)
	assert.Equal(t, "off", cfg.WorkloadIdentity, "dev and compose have no Kubernetes")
	assert.Equal(t, "cluster.local", cfg.WorkloadTrustDomain)
	assert.Equal(t, "https://kubernetes.default.svc", cfg.WorkloadAPIURL)
}

func TestWorkloadIdentityConfigValidation(t *testing.T) {
	t.Parallel()
	enforce := map[string]string{"CONCORD_WORKLOAD_IDENTITY": "enforce", "CONCORD_WORKLOAD_NAMESPACE": "concord"}
	cases := map[string]struct {
		env     map[string]string
		wantErr string // empty: the configuration is valid
	}{
		"off in dev":     {env: map[string]string{"CONCORD_WORKLOAD_IDENTITY": "off"}},
		"enforce in dev": {env: enforce},
		"off in prod": {
			env:     prodEnv(map[string]string{"CONCORD_WORKLOAD_IDENTITY": "off"}),
			wantErr: "CONCORD_WORKLOAD_IDENTITY: off is not allowed when CONCORD_ENV=prod",
		},
		"unset in prod defaults to off and is refused": {
			env:     prodEnv(nil),
			wantErr: "CONCORD_WORKLOAD_IDENTITY: off is not allowed when CONCORD_ENV=prod",
		},
		"enforce in prod": {env: prodEnv(enforce)},
		"unknown mode":    {env: map[string]string{"CONCORD_WORKLOAD_IDENTITY": "warn"}, wantErr: "CONCORD_WORKLOAD_IDENTITY: must be one of off, enforce"},
		"enforce without a namespace": {
			env:     map[string]string{"CONCORD_WORKLOAD_IDENTITY": "enforce"},
			wantErr: "CONCORD_WORKLOAD_NAMESPACE: is required when CONCORD_WORKLOAD_IDENTITY=enforce",
		},
		"enforce without a trust domain": {
			env:     map[string]string{"CONCORD_WORKLOAD_IDENTITY": "enforce", "CONCORD_WORKLOAD_NAMESPACE": "concord", "CONCORD_WORKLOAD_TRUST_DOMAIN": " "},
			wantErr: "CONCORD_WORKLOAD_TRUST_DOMAIN",
		},
		"plain http API server in prod": {
			env:     prodEnv(map[string]string{"CONCORD_WORKLOAD_IDENTITY": "enforce", "CONCORD_WORKLOAD_NAMESPACE": "concord", "CONCORD_WORKLOAD_API_URL": "http://kubernetes.default.svc"}),
			wantErr: "CONCORD_WORKLOAD_API_URL: must use https when CONCORD_ENV=prod",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := load(t, tc.env)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, config.ErrInvalid)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestWorkloadInterceptors(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.DiscardHandler)
	enforcing := func(extra app.WorkloadEnv) app.Config {
		extra.WorkloadIdentity, extra.WorkloadNamespace, extra.WorkloadTrustDomain = "enforce", "concord", "cluster.local"
		if extra.WorkloadIssuer == "" {
			extra.WorkloadIssuer = "https://kubernetes.default.svc.cluster.local"
		}
		if extra.WorkloadAPIURL == "" {
			extra.WorkloadAPIURL = "https://kubernetes.default.svc"
		}
		return app.Config{WorkloadEnv: extra}
	}

	t.Run("off installs nothing", func(t *testing.T) {
		t.Parallel()
		interceptors, err := app.WorkloadInterceptors(app.Config{WorkloadEnv: app.WorkloadEnv{WorkloadIdentity: "off"}}, nil, logger)

		require.NoError(t, err)
		assert.Empty(t, interceptors)
	})
	t.Run("enforce installs the allow-list check", func(t *testing.T) {
		t.Parallel()
		interceptors, err := app.WorkloadInterceptors(enforcing(app.WorkloadEnv{}), nil, logger)

		require.NoError(t, err)
		assert.Len(t, interceptors, 1)
	})
	t.Run("a missing cluster CA file fails at startup", func(t *testing.T) {
		t.Parallel()
		_, err := app.WorkloadInterceptors(enforcing(app.WorkloadEnv{WorkloadAPICAFile: filepath.Join(t.TempDir(), "missing")}), nil, logger)

		assert.ErrorContains(t, err, "cluster CA")
	})
	t.Run("an unusable API URL fails at startup", func(t *testing.T) {
		t.Parallel()
		_, err := app.WorkloadInterceptors(enforcing(app.WorkloadEnv{WorkloadAPIURL: "kubernetes"}), nil, logger)

		assert.ErrorContains(t, err, "APIURL")
	})
}
