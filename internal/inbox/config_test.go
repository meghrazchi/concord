package inbox_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox"
	"github.com/meghrazchi/concord/internal/platform/config"
)

var (
	inboxToken   = strings.Repeat("i", 40)
	reportsToken = strings.Repeat("r", 40)
	hookSecret   = strings.Repeat("h", 40)
	stalwartPass = "stalwart-admin-secret-value"
)

// minimalEnv is the smallest valid environment.
func minimalEnv(extra map[string]string) map[string]string {
	e := map[string]string{
		"CONCORD_SERVICE_NAME": inbox.ServiceName, "CONCORD_CORE_URL": "http://core:8080",
		"CONCORD_INBOX_TOKEN": inboxToken, "CONCORD_STALWART_URL": "http://stalwart:8080",
		"CONCORD_STALWART_SECRET": stalwartPass, "CONCORD_INBOX_HOOK_SECRET": hookSecret,
		"CONCORD_CLAMD_ADDR": "clamav:3310",
	}
	for k, v := range extra {
		e[k] = v
	}
	return e
}

func load(env map[string]string) (inbox.Config, error) {
	var cfg inbox.Config
	err := config.Load(&cfg, config.WithEnvironment(env))
	return cfg, err
}

func TestConfigDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := load(minimalEnv(nil))
	require.NoError(t, err)
	assert.Equal(t, "default", cfg.Shard)
	assert.Equal(t, "reject", cfg.VirusAction)
	assert.Equal(t, "none", cfg.Attachments)
	assert.Equal(t, int64(25<<20), cfg.MaxMessageBytes)
	assert.Equal(t, 8, cfg.ReconcileConcurrency)
	assert.False(t, cfg.RouteAllowPrivate)
	assert.Equal(t, "memory", cfg.Search.Driver)
	assert.Equal(t, 1024, cfg.IndexQueueSize)
	assert.Equal(t, 4, cfg.IndexWorkers)
	assert.Equal(t, 30*time.Second, cfg.IndexTimeout)
}

func TestConfigValidation(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"role":            {map[string]string{"CONCORD_INBOX_ROLE": "both"}, "CONCORD_INBOX_ROLE"},
		"core url":        {map[string]string{"CONCORD_CORE_URL": "core:8080"}, "CONCORD_CORE_URL"},
		"inbox token":     {map[string]string{"CONCORD_INBOX_TOKEN": "short"}, "CONCORD_INBOX_TOKEN"},
		"reports token":   {map[string]string{"CONCORD_INBOX_REPORT_DOMAINS": "concord.example"}, "CONCORD_REPORTS_TOKEN"},
		"shard":           {map[string]string{"CONCORD_INBOX_SHARD": "Shard One"}, "CONCORD_INBOX_SHARD"},
		"stalwart url":    {map[string]string{"CONCORD_STALWART_URL": "http://u:p@stalwart"}, "CONCORD_STALWART_URL"},
		"stalwart secret": {map[string]string{"CONCORD_STALWART_SECRET": ""}, "CONCORD_STALWART_SECRET"},
		"hook secret":     {map[string]string{"CONCORD_INBOX_HOOK_SECRET": "short"}, "CONCORD_INBOX_HOOK_SECRET"},
		"previous secret": {map[string]string{"CONCORD_INBOX_HOOK_SECRET_PREVIOUS": "short"}, "CONCORD_INBOX_HOOK_SECRET_PREVIOUS"},
		"clamd":           {map[string]string{"CONCORD_CLAMD_ADDR": "clamav"}, "CONCORD_CLAMD_ADDR"},
		"virus action":    {map[string]string{"CONCORD_INBOX_VIRUS_ACTION": "ignore"}, "CONCORD_INBOX_VIRUS_ACTION"},
		"private in prod": {map[string]string{"CONCORD_ENV": "prod", "CONCORD_INBOX_ROUTE_ALLOW_PRIVATE": "true"}, "CONCORD_INBOX_ROUTE_ALLOW_PRIVATE"},
		"attachments":     {map[string]string{"CONCORD_INBOX_ATTACHMENTS": "disk"}, "CONCORD_INBOX_ATTACHMENTS"},
		"s3 bucket":       {map[string]string{"CONCORD_INBOX_ATTACHMENTS": "s3"}, "CONCORD_INBOX_S3_BUCKET"},
		"s3 endpoint":     {map[string]string{"CONCORD_INBOX_ATTACHMENTS": "s3", "CONCORD_INBOX_S3_BUCKET": "b", "CONCORD_INBOX_S3_ENDPOINT": "x"}, "CONCORD_INBOX_S3_ENDPOINT"},
		"s3 in cluster":   {map[string]string{"CONCORD_ENV": "prod", "CONCORD_INBOX_ATTACHMENTS": "s3", "CONCORD_INBOX_S3_BUCKET": "b", "CONCORD_INBOX_S3_ENDPOINT": "https://seaweedfs-filer.concord-data.svc:8443"}, "reachable from the internet"},
		"concurrency":     {map[string]string{"CONCORD_INBOX_RECONCILE_CONCURRENCY": "0"}, "CONCORD_INBOX_RECONCILE_CONCURRENCY"},
		"max deletes":     {map[string]string{"CONCORD_INBOX_RECONCILE_MAX_DELETES": "0"}, "CONCORD_INBOX_RECONCILE_MAX_DELETES"},
		"max message":     {map[string]string{"CONCORD_INBOX_MAX_MESSAGE_BYTES": "10"}, "CONCORD_INBOX_MAX_MESSAGE_BYTES"},
		"interval":        {map[string]string{"CONCORD_INBOX_RECONCILE_INTERVAL": "10ms"}, "CONCORD_INBOX_RECONCILE_INTERVAL"},
		"clamd timeout":   {map[string]string{"CONCORD_CLAMD_TIMEOUT": "1h"}, "CONCORD_CLAMD_TIMEOUT"},
		"route timeout":   {map[string]string{"CONCORD_INBOX_ROUTE_TIMEOUT": "0s"}, "CONCORD_INBOX_ROUTE_TIMEOUT"},
		"index queue":     {map[string]string{"CONCORD_INBOX_INDEX_QUEUE_SIZE": "0"}, "CONCORD_INBOX_INDEX_QUEUE_SIZE"},
		"index workers":   {map[string]string{"CONCORD_INBOX_INDEX_WORKERS": "0"}, "CONCORD_INBOX_INDEX_WORKERS"},
		"index timeout":   {map[string]string{"CONCORD_INBOX_INDEX_TIMEOUT": "0s"}, "CONCORD_INBOX_INDEX_TIMEOUT"},
		"search driver":   {map[string]string{"CONCORD_SEARCH_DRIVER": "elastic"}, "CONCORD_SEARCH_DRIVER"},
		"search keys": {
			map[string]string{
				"CONCORD_SEARCH_DRIVER": "meilisearch", "CONCORD_SEARCH_URL": "http://meilisearch:7700",
				"CONCORD_SEARCH_SEARCH_KEY": "search-only", "CONCORD_SEARCH_SEARCH_KEY_UID": "uid",
			},
			"CONCORD_SEARCH_INDEX_KEY",
		},
		"search keys for the reconciler": {
			map[string]string{
				"CONCORD_INBOX_ROLE": "reconcile", "CONCORD_SEARCH_DRIVER": "meilisearch", "CONCORD_SEARCH_URL": "http://meilisearch:7700",
			},
			"CONCORD_SEARCH_INDEX_KEY",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := load(minimalEnv(tc.env))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestConfigErrorsNeverEchoSecrets loads an environment where every
// variable is wrong and checks that no token or secret value is printed.
func TestConfigErrorsNeverEchoSecrets(t *testing.T) {
	t.Parallel()
	leaky := "s3cr3t-value-that-must-not-leak"
	_, err := load(minimalEnv(map[string]string{
		"CONCORD_INBOX_TOKEN": leaky, "CONCORD_REPORTS_TOKEN": leaky, "CONCORD_INBOX_HOOK_SECRET": leaky,
		"CONCORD_INBOX_HOOK_SECRET_PREVIOUS": leaky, "CONCORD_INBOX_REPORT_DOMAINS": "concord.example",
		"CONCORD_STALWART_URL": "http://admin:" + leaky + "@stalwart",
	}))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), leaky)
	assert.NotContains(t, err.Error(), stalwartPass)
}

// TestConfigRoleRequiresOnlyItsSettings: each split role loads without the
// other role's settings, and still checks its own.
func TestConfigRoleRequiresOnlyItsSettings(t *testing.T) {
	t.Parallel()
	without := func(role string, drop ...string) map[string]string {
		e := minimalEnv(map[string]string{"CONCORD_INBOX_ROLE": role})
		for _, k := range drop {
			delete(e, k)
		}
		return e
	}
	cfg, err := load(without(inbox.RoleHook, "CONCORD_STALWART_URL", "CONCORD_STALWART_SECRET"))
	require.NoError(t, err)
	assert.True(t, cfg.Hooks())
	assert.False(t, cfg.Reconciles())

	reconcileOnly := without(inbox.RoleReconcile, "CONCORD_INBOX_HOOK_SECRET", "CONCORD_CLAMD_ADDR")
	reconcileOnly["CONCORD_INBOX_REPORT_DOMAINS"] = "concord.example"
	cfg, err = load(reconcileOnly)
	require.NoError(t, err)
	assert.False(t, cfg.Hooks())
	assert.True(t, cfg.Reconciles())

	// The reconciler deletes a purged organization's attachments and exports,
	// so when it is told they are in s3 it needs the buckets.
	for name, env := range map[string]map[string]string{
		"attachments": {"CONCORD_INBOX_ATTACHMENTS": "s3"},
		"exports":     {"CONCORD_INBOX_EXPORTS": "s3"},
	} {
		withStore := without(inbox.RoleReconcile)
		for k, v := range env {
			withStore[k] = v
		}
		_, err = load(withStore)
		require.ErrorContains(t, err, "BUCKET", name)
	}
	withBuckets := without(inbox.RoleReconcile)
	withBuckets["CONCORD_INBOX_ATTACHMENTS"], withBuckets["CONCORD_INBOX_S3_BUCKET"] = "s3", "inbound"
	withBuckets["CONCORD_INBOX_EXPORTS"], withBuckets["CONCORD_INBOX_EXPORT_S3_BUCKET"] = "s3", "exports"
	_, err = load(withBuckets)
	require.NoError(t, err)
	withBuckets["CONCORD_INBOX_S3_ENDPOINT"] = "not a url"
	_, err = load(withBuckets)
	require.ErrorContains(t, err, "CONCORD_INBOX_S3_ENDPOINT")
	withBuckets["CONCORD_INBOX_S3_ENDPOINT"] = ""
	withBuckets["CONCORD_INBOX_ATTACHMENTS"], withBuckets["CONCORD_INBOX_EXPORTS"] = "ftp", "ftp"
	_, err = load(withBuckets)
	require.ErrorContains(t, err, "CONCORD_INBOX_ATTACHMENTS")
	require.ErrorContains(t, err, "CONCORD_INBOX_EXPORTS")

	_, err = load(without(inbox.RoleHook, "CONCORD_INBOX_HOOK_SECRET"))
	require.ErrorContains(t, err, "CONCORD_INBOX_HOOK_SECRET")
	_, err = load(without(inbox.RoleReconcile, "CONCORD_STALWART_SECRET"))
	require.ErrorContains(t, err, "CONCORD_STALWART_SECRET")
}

func TestInternalEndpoint(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]bool{
		"https://seaweedfs-filer.concord-data.svc:8443": true,
		"http://seaweedfs:8333":                         true,
		"https://s3.cluster.local":                      true,
		"http://localhost:9000":                         true,
		"http://127.0.0.1:9000":                         true,
		"http://10.0.1.5":                               true,
		"http://[fd00::1]":                              true,
		"http://169.254.169.254":                        true,
		"https://files.concord.example":                 false,
		"https://s3.eu-central-1.amazonaws.com":         false,
		"":                                              false,
	} {
		assert.Equal(t, want, inbox.InternalEndpoint(raw), raw)
	}
}

func TestConfigS3Attachments(t *testing.T) {
	t.Parallel()
	cfg, err := load(minimalEnv(map[string]string{
		"CONCORD_INBOX_ATTACHMENTS": "s3", "CONCORD_INBOX_S3_BUCKET": "inbound",
		"CONCORD_INBOX_S3_ENDPOINT": "http://seaweedfs:8333", "CONCORD_INBOX_S3_PATH_STYLE": "true",
		"CONCORD_INBOX_REPORT_DOMAINS": "concord.example,dmarc.concord.example", "CONCORD_REPORTS_TOKEN": reportsToken,
	}))
	require.NoError(t, err)
	assert.Equal(t, []string{"concord.example", "dmarc.concord.example"}, cfg.ReportDomains)
	assert.True(t, cfg.S3PathStyle)
}

func lifecycleEnv(extra map[string]string) map[string]string {
	env := minimalEnv(map[string]string{
		"CONCORD_INBOX_ROLE": inbox.RoleReconcile, "CONCORD_INBOX_LIFECYCLE": "true",
		"CONCORD_STALWART_MASTER_USER": "concord-lifecycle", "CONCORD_STALWART_MASTER_SECRET": "master-secret-value",
	})
	for key, value := range extra {
		env[key] = value
	}
	return env
}

func TestConfigLifecycleIsOffByDefault(t *testing.T) {
	t.Parallel()
	cfg, err := load(minimalEnv(nil))
	require.NoError(t, err)
	assert.False(t, cfg.Lifecycle)
	assert.Equal(t, "none", cfg.Exports)
	assert.Equal(t, 10*time.Minute, cfg.LifecycleInterval)
}

func TestConfigLifecycleValidation(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"valid with no export store": {env: nil},
		"valid with an s3 export store": {env: map[string]string{
			"CONCORD_INBOX_EXPORTS": "s3", "CONCORD_INBOX_EXPORT_S3_BUCKET": "exports",
			"CONCORD_INBOX_S3_ENDPOINT": "https://files.concord.example",
		}},
		"master user missing":          {env: map[string]string{"CONCORD_STALWART_MASTER_USER": ""}, want: "STALWART_MASTER_USER"},
		"master secret missing":        {env: map[string]string{"CONCORD_STALWART_MASTER_SECRET": ""}, want: "STALWART_MASTER_USER"},
		"unknown export store":         {env: map[string]string{"CONCORD_INBOX_EXPORTS": "ftp"}, want: "CONCORD_INBOX_EXPORTS"},
		"s3 export store needs bucket": {env: map[string]string{"CONCORD_INBOX_EXPORTS": "s3"}, want: "CONCORD_INBOX_EXPORT_S3_BUCKET"},
		"s3 endpoint must be a URL": {env: map[string]string{
			"CONCORD_INBOX_EXPORTS": "s3", "CONCORD_INBOX_EXPORT_S3_BUCKET": "exports", "CONCORD_INBOX_S3_ENDPOINT": "files",
		}, want: "CONCORD_INBOX_S3_ENDPOINT"},
		"prod refuses a cluster-internal export endpoint": {env: map[string]string{
			"CONCORD_ENV": "prod", "CONCORD_INBOX_EXPORTS": "s3", "CONCORD_INBOX_EXPORT_S3_BUCKET": "exports",
			"CONCORD_INBOX_S3_ENDPOINT": "http://seaweedfs:8333",
		}, want: "reachable from the internet"},
		"batch size too large":   {env: map[string]string{"CONCORD_INBOX_LIFECYCLE_BATCH_SIZE": "5000"}, want: "CONCORD_INBOX_LIFECYCLE_BATCH_SIZE"},
		"interval too short":     {env: map[string]string{"CONCORD_INBOX_LIFECYCLE_INTERVAL": "1s"}, want: "CONCORD_INBOX_LIFECYCLE_INTERVAL"},
		"export limit too small": {env: map[string]string{"CONCORD_INBOX_EXPORT_MAX_BYTES": "10"}, want: "CONCORD_INBOX_EXPORT_MAX_BYTES"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := load(lifecycleEnv(tc.env))
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), "master-secret-value")
		})
	}
}

func TestConfigSharedMailboxes(t *testing.T) {
	t.Parallel()
	cfg, err := load(minimalEnv(nil))
	require.NoError(t, err)
	assert.False(t, cfg.SharedMailboxes, "off by default")
	assert.Equal(t, time.Hour, cfg.ShareRefresh)

	on := map[string]string{"CONCORD_INBOX_ROLE": inbox.RoleReconcile, "CONCORD_INBOX_SHARED_MAILBOXES": "true"}
	_, err = load(minimalEnv(on))
	require.ErrorContains(t, err, "STALWART_MASTER_USER", "it logs in as each shared mailbox through the master user")

	on["CONCORD_STALWART_MASTER_USER"], on["CONCORD_STALWART_MASTER_SECRET"] = "concord-shares", "master-secret-value"
	cfg, err = load(minimalEnv(on))
	require.NoError(t, err)
	assert.True(t, cfg.SharedMailboxes)

	on["CONCORD_INBOX_SHARE_REFRESH"] = "1s"
	_, err = load(minimalEnv(on))
	require.ErrorContains(t, err, "CONCORD_INBOX_SHARE_REFRESH")
}

func TestConfigLifecycleIgnoredWithoutTheReconcileRole(t *testing.T) {
	t.Parallel()
	_, err := load(minimalEnv(map[string]string{
		"CONCORD_INBOX_ROLE": inbox.RoleHook, "CONCORD_INBOX_LIFECYCLE": "true",
	}))
	require.NoError(t, err)
}
