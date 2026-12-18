package app_test

import (
	"bytes"
	"context"
	"io"
	"maps"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/resolver/authoritative"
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
	assert.Equal(t, "memory", cfg.RateLimitDriver)
	assert.Empty(t, cfg.DispatchDriver)
	assert.Empty(t, cfg.KeysDriver)
	assert.Empty(t, cfg.DatabaseURL)
	assert.Equal(t, int32(20), cfg.DatabaseMaxConns)
	assert.Equal(t, int32(0), cfg.DatabaseMinConns)
	assert.Equal(t, 30*time.Minute, cfg.DatabaseMaxConnLifetime)
	assert.Equal(t, 5*time.Minute, cfg.DatabaseMaxConnIdleTime)
	assert.Equal(t, 5*time.Second, cfg.DatabaseStatementTimeout)
	assert.Equal(t, 5*time.Second, cfg.DatabaseConnectTimeout)
	assert.True(t, cfg.DNSReconcile, "the DNS reconciler runs by default")
}

func TestConfigDatabase(t *testing.T) {
	t.Parallel()
	const url = "postgres://concord_app:s3cret-pw@db.internal:5432/concord"
	postgresEnv := func(extra map[string]string) map[string]string {
		env := map[string]string{"CONCORD_STORE_DRIVER": "postgres", "CONCORD_DATABASE_URL": url}
		for k, v := range extra {
			env[k] = v
		}
		return env
	}
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"store without url": {map[string]string{"CONCORD_STORE_DRIVER": "postgres"}, "CONCORD_DATABASE_URL: is required"},
		"blob without url":  {map[string]string{"CONCORD_BLOB_DRIVER": "postgres"}, "CONCORD_DATABASE_URL: is required"},
		"blank url":         {postgresEnv(map[string]string{"CONCORD_DATABASE_URL": "  "}), "CONCORD_DATABASE_URL: is required"},
		"bad url": {
			postgresEnv(map[string]string{"CONCORD_DATABASE_URL": "postgres://u:s3cret-pw@[::1"}), "CONCORD_DATABASE_URL: is not a valid",
		},
		"zero max conns":     {postgresEnv(map[string]string{"CONCORD_DATABASE_MAX_CONNS": "0"}), "CONCORD_DATABASE_MAX_CONNS"},
		"huge max conns":     {postgresEnv(map[string]string{"CONCORD_DATABASE_MAX_CONNS": "5000"}), "CONCORD_DATABASE_MAX_CONNS"},
		"negative min conns": {postgresEnv(map[string]string{"CONCORD_DATABASE_MIN_CONNS": "-1"}), "CONCORD_DATABASE_MIN_CONNS"},
		"min above max": {
			postgresEnv(map[string]string{"CONCORD_DATABASE_MIN_CONNS": "30"}), "CONCORD_DATABASE_MIN_CONNS",
		},
		"zero lifetime":  {postgresEnv(map[string]string{"CONCORD_DATABASE_MAX_CONN_LIFETIME": "0s"}), "CONCORD_DATABASE_MAX_CONN_LIFETIME"},
		"zero idle":      {postgresEnv(map[string]string{"CONCORD_DATABASE_MAX_CONN_IDLE_TIME": "0s"}), "CONCORD_DATABASE_MAX_CONN_IDLE_TIME"},
		"zero statement": {postgresEnv(map[string]string{"CONCORD_DATABASE_STATEMENT_TIMEOUT": "0s"}), "CONCORD_DATABASE_STATEMENT_TIMEOUT"},
		"zero connect":   {postgresEnv(map[string]string{"CONCORD_DATABASE_CONNECT_TIMEOUT": "-1s"}), "CONCORD_DATABASE_CONNECT_TIMEOUT"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := load(t, tc.env)
			require.ErrorIs(t, err, config.ErrInvalid)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), "s3cret-pw", "the URL must never be echoed")
		})
	}

	cfg, err := load(t, postgresEnv(map[string]string{"CONCORD_BLOB_DRIVER": "postgres", "CONCORD_DATABASE_MAX_CONNS": "8", "CONCORD_DATABASE_MIN_CONNS": "2"}))
	require.NoError(t, err)
	assert.Equal(t, int32(8), cfg.DatabaseMaxConns)
	assert.Equal(t, int32(2), cfg.DatabaseMinConns)

	_, err = load(t, map[string]string{"CONCORD_DATABASE_MAX_CONNS": "0"})
	require.NoError(t, err, "database variables are not checked without a postgres driver")
}

// unbuildableKeysEnv selects the transit keys driver with a valid
// configuration whose CA file is missing: it passes validation and fails when
// the drivers are built.
func unbuildableKeysEnv() map[string]string {
	return map[string]string{
		"CONCORD_KEYS_DRIVER": "transit", "CONCORD_KEYS_TRANSIT_ADDR": "https://openbao.invalid:8200",
		"CONCORD_KEYS_TRANSIT_KEY_NAME": "k", "CONCORD_KEYS_TRANSIT_AUTH_ROLE": "r",
		"CONCORD_KEYS_TRANSIT_CA_FILE": "/nonexistent/ca.pem",
	}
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
		"unknown ratelimit":   {map[string]string{"CONCORD_RATELIMIT_DRIVER": "redis"}, "CONCORD_RATELIMIT_DRIVER"},
		"ratelimit memory in prod": {
			map[string]string{"CONCORD_ENV": "prod", "CONCORD_STORE_DRIVER": "postgres"}, "CONCORD_RATELIMIT_DRIVER",
		},
		"unknown blob driver": {map[string]string{"CONCORD_BLOB_DRIVER": "gcs"}, "CONCORD_BLOB_DRIVER"},
		"s3 without keys":     {map[string]string{"CONCORD_BLOB_DRIVER": "s3", "CONCORD_S3_BUCKET": "blobs"}, "CONCORD_KEYS_DRIVER: is required when CONCORD_BLOB_DRIVER=s3"},
		"s3 without bucket":   {map[string]string{"CONCORD_BLOB_DRIVER": "s3", "CONCORD_KEYS_DRIVER": "memory"}, "CONCORD_S3_BUCKET"},
		"s3 bad bucket": {
			map[string]string{"CONCORD_BLOB_DRIVER": "s3", "CONCORD_KEYS_DRIVER": "memory", "CONCORD_S3_BUCKET": "Bad_Bucket"}, "CONCORD_S3_BUCKET",
		},
		"s3 bad sse": {
			map[string]string{"CONCORD_BLOB_DRIVER": "s3", "CONCORD_KEYS_DRIVER": "memory", "CONCORD_S3_BUCKET": "blobs", "CONCORD_S3_SSE": "x"}, "CONCORD_S3_SSE",
		},
		"s3 zero timeout": {
			map[string]string{"CONCORD_BLOB_DRIVER": "s3", "CONCORD_KEYS_DRIVER": "memory", "CONCORD_S3_BUCKET": "blobs", "CONCORD_S3_TIMEOUT": "0s"}, "CONCORD_S3_TIMEOUT",
		},
		"s3 http endpoint in prod": {
			map[string]string{"CONCORD_ENV": "prod", "CONCORD_BLOB_DRIVER": "s3", "CONCORD_S3_BUCKET": "blobs", "CONCORD_S3_ENDPOINT": "http://seaweedfs:8333"},
			"CONCORD_S3_ENDPOINT: must use https",
		},
		"blob memory in prod": {
			map[string]string{"CONCORD_ENV": "prod", "CONCORD_STORE_DRIVER": "postgres", "CONCORD_RATELIMIT_DRIVER": "valkey"},
			"CONCORD_BLOB_DRIVER",
		},
		"negative reconcile interval": {map[string]string{"CONCORD_DNS_RECONCILE_ACTIVE_INTERVAL": "-1h"}, "CONCORD_DNS_RECONCILE_ACTIVE_INTERVAL"},
		"bad ownership zone":          {map[string]string{"CONCORD_DNS_OWNERSHIP_ZONE": "not a zone"}, "CONCORD_DNS_OWNERSHIP_ZONE"},
		"single label ownership zone": {map[string]string{"CONCORD_DNS_OWNERSHIP_ZONE": "verify"}, "CONCORD_DNS_OWNERSHIP_ZONE"},
		"negative ownership loss":     {map[string]string{"CONCORD_DNS_OWNERSHIP_LOSS_AFTER": "-1h"}, "CONCORD_DNS_OWNERSHIP_LOSS_AFTER"},
		"negative reconcile concurrency": {
			map[string]string{"CONCORD_DNS_RECONCILE_CONCURRENCY": "-2"}, "CONCORD_DNS_RECONCILE_CONCURRENCY",
		},
		"reconcile retry above max": {
			map[string]string{"CONCORD_DNS_RECONCILE_RETRY_MIN": "2h", "CONCORD_DNS_RECONCILE_RETRY_MAX": "1h"}, "retry_min",
		},
		"negative usage interval":     {map[string]string{"CONCORD_USAGE_AGGREGATOR_INTERVAL": "-1m"}, "CONCORD_USAGE_AGGREGATOR_*"},
		"usage batch too large":       {map[string]string{"CONCORD_USAGE_AGGREGATOR_BATCH": "10001"}, "batch_size"},
		"usage interval too short":    {map[string]string{"CONCORD_USAGE_AGGREGATOR_INTERVAL": "10ms"}, "interval"},
		"negative purge interval":     {map[string]string{"CONCORD_BODY_PURGE_INTERVAL": "-1m"}, "CONCORD_BODY_PURGE_*"},
		"purge batch too large":       {map[string]string{"CONCORD_BODY_PURGE_BATCH": "10001"}, "batch_size"},
		"purge interval too short":    {map[string]string{"CONCORD_BODY_PURGE_INTERVAL": "10ms"}, "interval"},
		"negative rotation interval":  {map[string]string{"CONCORD_DKIM_ROTATION_INTERVAL": "-1h"}, "CONCORD_DKIM_ROTATION_*"},
		"rotation interval too short": {map[string]string{"CONCORD_DKIM_ROTATION_INTERVAL": "1s"}, "CONCORD_DKIM_ROTATION_*"},
		"rotation too early":          {map[string]string{"CONCORD_DKIM_ROTATION_AFTER": "24h"}, "CONCORD_DKIM_ROTATION_*"},
		"retire window too short":     {map[string]string{"CONCORD_DKIM_ROTATION_RETIRE_AFTER": "1h"}, "CONCORD_DKIM_ROTATION_*"},
		"rotation within the retire window": {
			map[string]string{"CONCORD_DKIM_ROTATION_AFTER": "240h", "CONCORD_DKIM_ROTATION_RETIRE_AFTER": "240h"}, "CONCORD_DKIM_ROTATION_*",
		},
		"negative reputation threshold": {map[string]string{"CONCORD_REPUTATION_BOUNCE_TRIP": "-0.1"}, "CONCORD_REPUTATION_*"},
		"reputation warn above trip": {
			map[string]string{"CONCORD_REPUTATION_BOUNCE_WARN": "0.05", "CONCORD_REPUTATION_BOUNCE_TRIP": "0.04"}, "bounce warn",
		},
		"inventory required with kumomta in prod": {
			map[string]string{"CONCORD_ENV": "prod", "CONCORD_TRANSPORT_DRIVER": "kumomta"}, "CONCORD_EGRESS_INVENTORY_FILE",
		},
		"negative content score":    {map[string]string{"CONCORD_CONTENT_WARN_SCORE": "-1"}, "CONCORD_CONTENT_*"},
		"content warn above reject": {map[string]string{"CONCORD_CONTENT_WARN_SCORE": "6"}, "content_warn_score"},
		"rspamd without url":        {map[string]string{"CONCORD_CONTENT_SCORER_DRIVER": "rspamd"}, "CONCORD_RSPAMD_URL"},
		"rspamd timeout too long": {
			map[string]string{"CONCORD_CONTENT_SCORER_DRIVER": "rspamd", "CONCORD_RSPAMD_URL": "http://rspamd:11333", "CONCORD_RSPAMD_TIMEOUT": "1m"},
			"CONCORD_RSPAMD_TIMEOUT",
		},
		"unknown content scorer": {map[string]string{"CONCORD_CONTENT_SCORER_DRIVER": "spamassassin"}, "CONCORD_CONTENT_SCORER_DRIVER"},
		"content scorer memory in prod": {
			map[string]string{"CONCORD_ENV": "prod", "CONCORD_CONTENT_SCORER_DRIVER": "memory"}, "CONCORD_CONTENT_SCORER_DRIVER",
		},
		"invalidation memory in prod": {
			map[string]string{"CONCORD_ENV": "prod", "CONCORD_STORE_DRIVER": "postgres", "CONCORD_RATELIMIT_DRIVER": "valkey", "CONCORD_INVALIDATION_DRIVER": "memory"},
			"CONCORD_INVALIDATION_DRIVER",
		},
		"keys local in prod": {
			map[string]string{"CONCORD_ENV": "prod", "CONCORD_STORE_DRIVER": "postgres", "CONCORD_RATELIMIT_DRIVER": "valkey", "CONCORD_KEYS_DRIVER": "local", "CONCORD_KEYS_LOCAL_KEKS": "v1:x"},
			"local is not allowed when CONCORD_ENV=prod",
		},
		"transit without address": {map[string]string{"CONCORD_KEYS_DRIVER": "transit", "CONCORD_KEYS_TRANSIT_KEY_NAME": "k"}, "CONCORD_KEYS_TRANSIT_*"},
		"transit without key name": {
			map[string]string{"CONCORD_KEYS_DRIVER": "transit", "CONCORD_KEYS_TRANSIT_ADDR": "https://openbao:8200", "CONCORD_KEYS_TRANSIT_AUTH_ROLE": "r"},
			"key name",
		},
		"transit without auth": {
			map[string]string{"CONCORD_KEYS_DRIVER": "transit", "CONCORD_KEYS_TRANSIT_ADDR": "https://openbao:8200", "CONCORD_KEYS_TRANSIT_KEY_NAME": "k"},
			"auth role",
		},
		"transit bad legacy keyring": {
			map[string]string{
				"CONCORD_KEYS_DRIVER": "transit", "CONCORD_KEYS_TRANSIT_ADDR": "https://openbao:8200", "CONCORD_KEYS_TRANSIT_KEY_NAME": "k",
				"CONCORD_KEYS_TRANSIT_AUTH_ROLE": "r", "CONCORD_KEYS_LOCAL_KEKS": "nope",
			},
			"CONCORD_KEYS_LOCAL_KEKS",
		},
		"transit static token in prod": {
			map[string]string{
				"CONCORD_ENV": "prod", "CONCORD_STORE_DRIVER": "postgres", "CONCORD_RATELIMIT_DRIVER": "valkey", "CONCORD_KEYS_DRIVER": "transit", "CONCORD_KEYS_TRANSIT_ADDR": "https://openbao:8200",
				"CONCORD_KEYS_TRANSIT_KEY_NAME": "k", "CONCORD_KEYS_TRANSIT_TOKEN": "s.dev",
			},
			"CONCORD_KEYS_TRANSIT_TOKEN",
		},
		"transit plain http in prod": {
			map[string]string{
				"CONCORD_ENV": "prod", "CONCORD_STORE_DRIVER": "postgres", "CONCORD_RATELIMIT_DRIVER": "valkey", "CONCORD_KEYS_DRIVER": "transit", "CONCORD_KEYS_TRANSIT_ADDR": "http://openbao:8200",
				"CONCORD_KEYS_TRANSIT_KEY_NAME": "k", "CONCORD_KEYS_TRANSIT_AUTH_ROLE": "r",
			},
			"CONCORD_KEYS_TRANSIT_ADDR",
		},
		"keys memory in prod": {
			map[string]string{"CONCORD_ENV": "prod", "CONCORD_STORE_DRIVER": "postgres", "CONCORD_RATELIMIT_DRIVER": "valkey", "CONCORD_KEYS_DRIVER": "memory"},
			"CONCORD_KEYS_DRIVER",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := load(t, tc.env)
			require.ErrorIs(t, err, config.ErrInvalid)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
	_, err := load(t, map[string]string{
		"CONCORD_ENV": "prod", "CONCORD_STORE_DRIVER": "postgres", "CONCORD_RATELIMIT_DRIVER": "valkey", "CONCORD_BLOB_DRIVER": "s3",
		"CONCORD_KEYS_DRIVER": "transit", "CONCORD_KEYS_TRANSIT_ADDR": "https://openbao.platform.svc:8200",
		"CONCORD_KEYS_TRANSIT_KEY_NAME": "concord-kek", "CONCORD_KEYS_TRANSIT_AUTH_ROLE": "concord-core", "CONCORD_S3_BUCKET": "concord-blobs",
		"CONCORD_S3_ENDPOINT":         "https://s3.internal:8333",
		"CONCORD_DATABASE_URL":        "postgres://concord_app@db.internal/concord",
		"CONCORD_VALKEY_URL":          "valkeys://concord:pw@valkey.internal:6380",
		"CONCORD_INVALIDATION_DRIVER": "nats", "CONCORD_NATS_URL": "nats://concord:pw@nats.internal:4222",
		"CONCORD_WORKLOAD_IDENTITY": "enforce", "CONCORD_WORKLOAD_NAMESPACE": "concord",
	})
	require.NoError(t, err, "postgres, valkey, s3 and transit are valid in prod")
	cfg, err := load(t, map[string]string{
		"CONCORD_DNS_RECONCILE": "false", "CONCORD_DNS_RECONCILE_ACTIVE_INTERVAL": "-1h",
	})
	require.NoError(t, err, "the reconciler variables are ignored when it is disabled")
	assert.False(t, cfg.DNSReconcile)
	assert.True(t, cfg.UsageAggregator, "the usage aggregator runs by default")
	cfg, err = load(t, map[string]string{
		"CONCORD_USAGE_AGGREGATOR": "false", "CONCORD_USAGE_AGGREGATOR_BATCH": "-1",
	})
	require.NoError(t, err, "the aggregator variables are ignored when it is disabled")
	assert.False(t, cfg.UsageAggregator)
	assert.True(t, cfg.BodyPurge, "the body purge job runs by default")
	cfg, err = load(t, map[string]string{
		"CONCORD_BODY_PURGE": "false", "CONCORD_BODY_PURGE_BATCH": "-1",
	})
	require.NoError(t, err, "the purge variables are ignored when it is disabled")
	assert.False(t, cfg.BodyPurge)
	assert.True(t, cfg.DKIMRotation, "the DKIM rotator runs by default")
	cfg, err = load(t, map[string]string{"CONCORD_DKIM_ROTATION": "false", "CONCORD_DKIM_ROTATION_AFTER": "1h"})
	require.NoError(t, err, "the rotation variables are ignored when it is disabled")
	assert.False(t, cfg.DKIMRotation)
}

func TestConfigValkey(t *testing.T) {
	t.Parallel()
	cfg, err := load(t, map[string]string{"CONCORD_RATELIMIT_DRIVER": "valkey", "CONCORD_VALKEY_URL": "valkey://localhost:6379"})
	require.NoError(t, err, "plaintext without a password is allowed outside prod")
	assert.Equal(t, 4, cfg.ValkeyPoolSize)
	assert.Equal(t, 100*time.Millisecond, cfg.ValkeyTimeout)
	assert.Equal(t, 2*time.Second, cfg.ValkeyDialTimeout)

	prod := func(env map[string]string) map[string]string {
		full := map[string]string{
			"CONCORD_ENV": "prod", "CONCORD_STORE_DRIVER": "postgres", "CONCORD_BLOB_DRIVER": "postgres",
			"CONCORD_DATABASE_URL": "postgres://concord_app@db.internal/concord", "CONCORD_RATELIMIT_DRIVER": "valkey",
			"CONCORD_INVALIDATION_DRIVER": "nats", "CONCORD_NATS_URL": "nats://concord:pw@nats.internal:4222",
			"CONCORD_WORKLOAD_IDENTITY": "enforce", "CONCORD_WORKLOAD_NAMESPACE": "concord",
		}
		for k, v := range env {
			full[k] = v
		}
		return full
	}
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"no url":         {map[string]string{"CONCORD_RATELIMIT_DRIVER": "valkey"}, "CONCORD_VALKEY_URL: is required"},
		"bad url":        {map[string]string{"CONCORD_RATELIMIT_DRIVER": "valkey", "CONCORD_VALKEY_URL": "http://:secretpw@h"}, "CONCORD_VALKEY_URL"},
		"pool":           {map[string]string{"CONCORD_RATELIMIT_DRIVER": "valkey", "CONCORD_VALKEY_URL": "valkey://h", "CONCORD_VALKEY_POOL_SIZE": "0"}, "CONCORD_VALKEY_POOL_SIZE"},
		"timeout":        {map[string]string{"CONCORD_RATELIMIT_DRIVER": "valkey", "CONCORD_VALKEY_URL": "valkey://h", "CONCORD_VALKEY_TIMEOUT": "0s"}, "CONCORD_VALKEY_TIMEOUT"},
		"dial timeout":   {map[string]string{"CONCORD_RATELIMIT_DRIVER": "valkey", "CONCORD_VALKEY_URL": "valkey://h", "CONCORD_VALKEY_DIAL_TIMEOUT": "-1s"}, "CONCORD_VALKEY_DIAL_TIMEOUT"},
		"prod plaintext": {prod(map[string]string{"CONCORD_VALKEY_URL": "valkey://:secretpw@valkey.internal"}), "must use TLS"},
		"prod no auth":   {prod(map[string]string{"CONCORD_VALKEY_URL": "valkeys://valkey.internal"}), "must carry a password"},
		"prod skip verify": {
			prod(map[string]string{"CONCORD_VALKEY_URL": "valkeys://:secretpw@valkey.internal?skip_verify=true"}), "skip_verify",
		},
		// Regression: master_set built a Sentinel client with plaintext,
		// unauthenticated sentinel connections that passed the prod rules.
		"prod sentinel": {
			prod(map[string]string{"CONCORD_VALKEY_URL": "valkeys://:secretpw@sentinel.example:26379/0?master_set=mymaster"}), "CONCORD_VALKEY_URL",
		},
		"extra address": {
			map[string]string{"CONCORD_RATELIMIT_DRIVER": "valkey", "CONCORD_VALKEY_URL": "valkey://:secretpw@h?addr=other:6379"}, "CONCORD_VALKEY_URL",
		},
	} {
		_, err := load(t, tc.env)
		require.ErrorIs(t, err, config.ErrInvalid, name)
		assert.Contains(t, err.Error(), tc.want, name)
		assert.NotContains(t, err.Error(), "secretpw", "the URL is never echoed")
	}
	_, err = load(t, prod(map[string]string{"CONCORD_VALKEY_URL": "valkeys://concord:secretpw@valkey.internal:6380"}))
	require.NoError(t, err)
}

func TestBuildValkeyConnectsLazily(t *testing.T) {
	t.Parallel()
	d, err := app.Build(t.Context(), app.Config{
		StoreDriver: "memory", RateLimitDriver: "valkey", BlobDriver: "memory",
		ValkeyURL: "valkey://127.0.0.1:1", ValkeyPoolSize: 1, ValkeyTimeout: 50 * time.Millisecond, ValkeyDialTimeout: 50 * time.Millisecond,
	}, nil)
	require.NoError(t, err, "an unreachable server degrades readiness, not Build")
	require.NotNil(t, d.RateLimiter)
	require.NotNil(t, d.RateLimiterPinger)
	require.ErrorIs(t, d.RateLimiterPinger.Ping(t.Context()), model.ErrUnavailable)
	require.NoError(t, d.Close(t.Context()))
}

func TestBuildS3(t *testing.T) {
	t.Parallel()
	d, err := app.Build(t.Context(), app.Config{
		StoreDriver: "memory", RateLimitDriver: "memory", KeysDriver: "memory", BlobDriver: "s3",
		S3Env: app.S3Env{S3Endpoint: "http://127.0.0.1:1", S3Bucket: "blobs", S3PathStyle: true, S3Timeout: time.Second, S3MaxAttempts: 1},
	}, nil)
	require.NoError(t, err, "Build does not connect")
	require.NotNil(t, d.Blobs)
	require.NotNil(t, d.BlobPinger)
	require.Error(t, d.BlobPinger.Ping(t.Context()))
	require.NoError(t, d.Close(t.Context()))
}

// An object-store outage shows on /readyz but does not make the core
// unready.
func TestMainRunsCoreWithS3BlobReadiness(t *testing.T) {
	t.Parallel()
	env := baseEnv()
	env["CONCORD_KEYS_DRIVER"] = "memory"
	env["CONCORD_BLOB_DRIVER"] = "s3"
	env["CONCORD_S3_ENDPOINT"] = "http://127.0.0.1:1"
	env["CONCORD_S3_BUCKET"] = "blobs"
	env["CONCORD_S3_PATH_STYLE"] = "true"
	env["CONCORD_S3_TIMEOUT"] = "1s"
	env["CONCORD_S3_MAX_ATTEMPTS"] = "1"
	ctx, cancel := context.WithCancel(t.Context())
	admin := make(chan net.Addr, 1)
	code := make(chan int, 1)
	go func() {
		code <- app.Main(ctx, app.Options{Program: service.Program{
			Environ: env, Stdout: io.Discard,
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
	assert.Contains(t, string(body), `"blobs":"degraded"`)
	cancel()
	assert.Equal(t, service.ExitOK, <-code)
}

func TestMainRunsCoreWithValkeyReadiness(t *testing.T) {
	t.Parallel()
	redisServer := miniredis.RunT(t)
	env := baseEnv()
	env["CONCORD_RATELIMIT_DRIVER"] = "valkey"
	env["CONCORD_VALKEY_URL"] = "valkey://" + redisServer.Addr()
	env["CONCORD_VALKEY_TIMEOUT"] = "5s" // loaded CI runners
	ctx, cancel := context.WithCancel(t.Context())
	admin := make(chan net.Addr, 1)
	code := make(chan int, 1)
	go func() {
		code <- app.Main(ctx, app.Options{Program: service.Program{
			Environ: env, Stdout: io.Discard,
			OnListening: func(_, a net.Addr) { admin <- a },
		}})
	}()
	url := "http://" + (<-admin).String() + "/readyz"
	ready := func() (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode, string(body)
	}
	status, body := ready()
	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, `"ratelimit":"ok"`)
	redisServer.SetError("ERR down")
	status, body = ready()
	// A Valkey outage refuses sends (fail closed) but must not pull every
	// core pod from the Service: the check is reported, not gating.
	assert.Equal(t, http.StatusOK, status, "the core stays ready when Valkey fails")
	assert.Contains(t, body, `"ratelimit":"degraded"`)
	cancel()
	assert.Equal(t, service.ExitOK, <-code)
}

func TestBuildMemory(t *testing.T) {
	t.Parallel()
	drivers, err := app.Build(t.Context(), app.Config{StoreDriver: "memory", RateLimitDriver: "memory", BlobDriver: "memory"}, nil)
	require.NoError(t, err)
	require.NotNil(t, drivers.Blobs)
	require.NotNil(t, drivers.Stores.Organizations)
	require.NotNil(t, drivers.Stores.Credentials)
	require.NotNil(t, drivers.Stores.Domains)
	require.NotNil(t, drivers.Stores.Suppressions)
	require.NotNil(t, drivers.Stores.Messages)
	require.NotNil(t, drivers.Stores.Idempotency)
	require.NotNil(t, drivers.Stores.Audit)
	require.NotNil(t, drivers.Stores.Outbox)
	require.NotNil(t, drivers.Tx)
	require.NoError(t, drivers.StorePinger.Ping(t.Context()))
	require.NotNil(t, drivers.RateLimiter)
	require.NotNil(t, drivers.Reputation)
	require.NotNil(t, drivers.Egress)
	assert.Nil(t, drivers.Dispatcher)
	assert.Nil(t, drivers.Keys)
	require.NoError(t, drivers.Close(t.Context()))

	drivers, err = app.Build(t.Context(), app.Config{StoreDriver: "memory", RateLimitDriver: "memory", KeysDriver: "memory", BlobDriver: "memory"}, nil)
	require.NoError(t, err)
	ct, err := drivers.Keys.Encrypt(t.Context(), []byte("x"), []byte("aad"))
	require.NoError(t, err)
	pt, err := drivers.Keys.Decrypt(t.Context(), ct, []byte("aad"))
	require.NoError(t, err)
	assert.Equal(t, []byte("x"), pt)
}

func TestBuildErrors(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		cfg         app.Config
		unavailable bool
		want        string
	}{
		"postgres no url":     {app.Config{StoreDriver: "postgres"}, false, "CONCORD_DATABASE_URL"},
		"postgres blob url":   {app.Config{StoreDriver: "memory", RateLimitDriver: "memory", BlobDriver: "postgres"}, false, "CONCORD_DATABASE_URL"},
		"postgres then fail":  {app.Config{StoreDriver: "postgres", DatabaseURL: unreachable}, false, "CONCORD_RATELIMIT_DRIVER"},
		"unknown store":       {app.Config{StoreDriver: "x"}, false, "CONCORD_STORE_DRIVER"},
		"nats bad streams":    {app.Config{StoreDriver: "memory", RateLimitDriver: "memory", BlobDriver: "memory", DispatchDriver: "nats", NATSURL: "nats://127.0.0.1:1"}, false, "CONCORD_NATS_*"},
		"unknown dispatch":    {app.Config{StoreDriver: "memory", RateLimitDriver: "memory", BlobDriver: "memory", DispatchDriver: "x"}, false, "CONCORD_DISPATCH_DRIVER"},
		"transit bad config":  {app.Config{StoreDriver: "memory", RateLimitDriver: "memory", KeysDriver: "transit"}, false, "CONCORD_KEYS_TRANSIT_*"},
		"transit bad legacy":  {app.Config{StoreDriver: "memory", RateLimitDriver: "memory", KeysDriver: "transit", KeysLocalKEKs: "nope"}, false, "CONCORD_KEYS_LOCAL_KEKS"},
		"local keys bad ring": {app.Config{StoreDriver: "memory", RateLimitDriver: "memory", KeysDriver: "local", KeysLocalKEKs: "nope"}, false, "CONCORD_KEYS_LOCAL_KEKS"},
		"unknown resolver":    {app.Config{StoreDriver: "memory", RateLimitDriver: "memory", BlobDriver: "memory", ResolverDriver: "x"}, false, "CONCORD_RESOLVER_DRIVER"},
		"unknown scan":        {app.Config{StoreDriver: "memory", RateLimitDriver: "memory", BlobDriver: "memory", ScanDriver: "x"}, false, "CONCORD_SCAN_DRIVER"},
		"clamd bad addr":      {app.Config{StoreDriver: "memory", RateLimitDriver: "memory", BlobDriver: "memory", ScanDriver: "clamd", ClamdAddr: "::bad"}, false, "CONCORD_CLAMD_ADDR"},
		"unknown keys":        {app.Config{StoreDriver: "memory", RateLimitDriver: "memory", KeysDriver: "x"}, false, "CONCORD_KEYS_DRIVER"},
		"valkey bad url":      {app.Config{StoreDriver: "memory", RateLimitDriver: "valkey", ValkeyURL: "nope://"}, false, "CONCORD_VALKEY_*"},
		"unknown ratelimit":   {app.Config{StoreDriver: "memory", RateLimitDriver: "x"}, false, "CONCORD_RATELIMIT_DRIVER"},
		"no ratelimit":        {app.Config{StoreDriver: "memory"}, false, "CONCORD_RATELIMIT_DRIVER"},
		"s3 without keys":     {app.Config{StoreDriver: "memory", RateLimitDriver: "memory", BlobDriver: "s3"}, false, "CONCORD_KEYS_DRIVER is required"},
		"s3 bad config":       {app.Config{StoreDriver: "memory", RateLimitDriver: "memory", KeysDriver: "memory", BlobDriver: "s3"}, false, "CONCORD_S3_*"},
		"unknown blob":        {app.Config{StoreDriver: "memory", RateLimitDriver: "memory", BlobDriver: "x"}, false, "CONCORD_BLOB_DRIVER"},
		"no blob":             {app.Config{StoreDriver: "memory", RateLimitDriver: "memory"}, false, "CONCORD_BLOB_DRIVER"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := app.Build(t.Context(), tc.cfg, nil)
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

func TestBuildAuthoritativeResolver(t *testing.T) {
	t.Parallel()
	cfg := app.Config{StoreDriver: "memory", RateLimitDriver: "memory", BlobDriver: "memory", DNSVerifyMode: "authoritative", ResolverServer: "127.0.0.1:5353"}
	drivers, err := app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	assert.IsType(t, &authoritative.Resolver{}, drivers.Resolver)
}

// unreachable is a PostgreSQL URL nothing listens on.
const unreachable = "postgres://concord_app:pw@127.0.0.1:1/concord?connect_timeout=1"

func TestBuildPostgres(t *testing.T) {
	t.Parallel()
	for _, cfg := range []app.Config{
		{StoreDriver: "postgres", RateLimitDriver: "memory", BlobDriver: "postgres", DatabaseURL: unreachable},
		{StoreDriver: "postgres", RateLimitDriver: "memory", BlobDriver: "memory", DatabaseURL: unreachable, DatabaseStatementTimeout: time.Second},
		{StoreDriver: "memory", RateLimitDriver: "memory", BlobDriver: "postgres", DatabaseURL: unreachable},
	} {
		drivers, err := app.Build(t.Context(), cfg, nil)
		require.NoError(t, err, "the pool connects lazily")
		require.NotNil(t, drivers.Blobs)
		require.NotNil(t, drivers.Stores.Organizations)
		require.NotNil(t, drivers.Stores.Outbox)
		require.NotNil(t, drivers.Tx)
		if cfg.StoreDriver == "postgres" {
			err := drivers.StorePinger.Ping(t.Context())
			require.ErrorIs(t, err, model.ErrUnavailable)
			assert.NotContains(t, err.Error(), "pw@")
		}
		require.NoError(t, drivers.Close(t.Context()))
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

	stderr.Reset()
	env = baseEnv()
	env["CONCORD_STORE_DRIVER"] = "postgres"
	code = app.Main(t.Context(), app.Options{Program: service.Program{Environ: env, Stderr: &stderr}})
	assert.Equal(t, service.ExitConfigError, code)
	assert.Contains(t, stderr.String(), "CONCORD_DATABASE_URL")

	env = baseEnv()
	env["CONCORD_STORE_DRIVER"] = "postgres"
	env["CONCORD_DATABASE_URL"] = unreachable
	maps.Copy(env, unbuildableKeysEnv())
	code = app.Main(t.Context(), app.Options{Program: service.Program{Environ: env, Stdout: io.Discard}})
	assert.Equal(t, service.ExitRuntime, code)
}
