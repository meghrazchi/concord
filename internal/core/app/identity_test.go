package app_test

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

var consoleToken = strings.Repeat("k", 32)

func TestConsoleConfig(t *testing.T) {
	t.Parallel()
	base := map[string]string{
		"CONCORD_STORE_DRIVER": "memory", "CONCORD_RATELIMIT_DRIVER": "memory", "CONCORD_BLOB_DRIVER": "memory",
		"CONCORD_KEYS_DRIVER": "memory", "CONCORD_RESOLVER_DRIVER": "static", "CONCORD_SCAN_DRIVER": "noop",
		"CONCORD_TRANSPORT_DRIVER": "smtp", "CONCORD_CONSOLE_TOKEN": consoleToken,
	}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	cfg, err := load(t, with())
	require.NoError(t, err)
	require.NoError(t, cfg.Validate(), "dev without a mail org is fine")
	cfg, err = load(t, with("CONCORD_ENV", "prod", "CONCORD_CONSOLE_URL", "https://console.example",
		"CONCORD_IDENTITY_MAIL_ORG_ID", "org_01JE5Z3W3Q8V7K2N4M6P8R0T2V", "CONCORD_IDENTITY_MAIL_FROM", "no-reply@concord.example"))
	if err == nil {
		err = cfg.Validate()
	}
	if err != nil {
		assert.NotContains(t, err.Error(), "CONSOLE", "the console settings are complete")
		assert.NotContains(t, err.Error(), "CONCORD_IDENTITY_", "the console settings are complete")
	}
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"short token":  {with("CONCORD_CONSOLE_TOKEN", "short"), "CONSOLE_TOKEN"},
		"same token":   {with("CONCORD_WORKER_TOKEN", consoleToken), "CONSOLE_TOKEN"},
		"no keys":      {with("CONCORD_KEYS_DRIVER", ""), "KEYS_DRIVER"},
		"bad org":      {with("CONCORD_IDENTITY_MAIL_ORG_ID", "acme", "CONCORD_IDENTITY_MAIL_FROM", "a@b.example"), "IDENTITY_MAIL_ORG_ID"},
		"bad from":     {with("CONCORD_IDENTITY_MAIL_ORG_ID", "org_01JE5Z3W3Q8V7K2N4M6P8R0T2V", "CONCORD_IDENTITY_MAIL_FROM", "x"), "IDENTITY_MAIL_FROM"},
		"bad url":      {with("CONCORD_CONSOLE_URL", "console"), "CONSOLE_URL"},
		"prod no mail": {with("CONCORD_ENV", "prod"), "IDENTITY_MAIL_ORG_ID"},
		"prod http":    {with("CONCORD_ENV", "prod", "CONCORD_CONSOLE_URL", "http://console.example"), "CONSOLE_URL"},
		"pg no url":    {with("CONCORD_STORE_DRIVER", "postgres", "CONCORD_DATABASE_URL", "postgres://app@db/concord"), "IDENTITY_DATABASE_URL"},
		"pg bad url": {
			with("CONCORD_STORE_DRIVER", "postgres", "CONCORD_DATABASE_URL", "postgres://app@db/concord", "CONCORD_IDENTITY_DATABASE_URL", "::bad"),
			"IDENTITY_DATABASE_URL",
		},
	} {
		cfg, err := load(t, tc.env)
		if err == nil {
			err = cfg.Validate()
		}
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), tc.want, name)
		assert.NotContains(t, err.Error(), consoleToken, "%s: the token is never echoed", name)
	}
}

// TestWireServesIdentity wires the console plane over the memory drivers.
// Without a platform organization (development) identity mail is dropped
// and logged without its recipient.
func TestWireServesIdentity(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.ConsoleToken = consoleToken
	core, logs := wired(t, cfg)
	stop := core.Start(t.Context(), logging.New(io.Discard, logging.Options{}))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	client := corev1connect.NewIdentityServiceClient(srv.Client(), srv.URL)
	req := connect.NewRequest(&corev1.SignUpRequest{Email: "someone@example.com", Password: "correct horse battery"})
	req.Header().Set("Authorization", "Bearer "+consoleToken)
	_, err := client.SignUp(t.Context(), req)
	require.NoError(t, err)
	// The verification mail is sent after the answer; stopping the core
	// waits for it.
	require.NoError(t, stop(t.Context()))
	assert.Contains(t, logs.String(), "identity mail dropped")
	assert.NotContains(t, logs.String(), "someone@example.com", "no PII in logs")
	assert.NotContains(t, logs.String(), "correct horse battery")

	bad := connect.NewRequest(&corev1.SignUpRequest{})
	bad.Header().Set("Authorization", "Bearer "+seedKey)
	_, err = client.SignUp(t.Context(), bad)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "a tenant key is not the console")
}

func TestWireIdentityNeedsKeys(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.ConsoleToken = consoleToken
	cfg.KeysDriver = ""
	d, err := app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close(context.Background())) })
	_, err = app.Wire(cfg, d, logging.New(&bytes.Buffer{}, logging.Options{}))
	require.Error(t, err)

	cfg = memoryConfig()
	cfg.ConsoleToken = "short"
	d, err = app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	_, err = app.Wire(cfg, d, logging.New(&bytes.Buffer{}, logging.Options{}))
	require.Error(t, err)
}
