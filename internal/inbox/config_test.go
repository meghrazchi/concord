package inbox_test

import (
	"strings"
	"testing"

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
}

func TestConfigValidation(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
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
		"concurrency":     {map[string]string{"CONCORD_INBOX_RECONCILE_CONCURRENCY": "0"}, "CONCORD_INBOX_RECONCILE_CONCURRENCY"},
		"max deletes":     {map[string]string{"CONCORD_INBOX_RECONCILE_MAX_DELETES": "0"}, "CONCORD_INBOX_RECONCILE_MAX_DELETES"},
		"max message":     {map[string]string{"CONCORD_INBOX_MAX_MESSAGE_BYTES": "10"}, "CONCORD_INBOX_MAX_MESSAGE_BYTES"},
		"interval":        {map[string]string{"CONCORD_INBOX_RECONCILE_INTERVAL": "10ms"}, "CONCORD_INBOX_RECONCILE_INTERVAL"},
		"clamd timeout":   {map[string]string{"CONCORD_CLAMD_TIMEOUT": "1h"}, "CONCORD_CLAMD_TIMEOUT"},
		"route timeout":   {map[string]string{"CONCORD_INBOX_ROUTE_TIMEOUT": "0s"}, "CONCORD_INBOX_ROUTE_TIMEOUT"},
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
