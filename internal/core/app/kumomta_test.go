package app_test

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

var verpSecret = strings.Repeat("v", 32)

func TestKumoMTAValidation(t *testing.T) {
	t.Parallel()
	kumo := func(extra map[string]string) map[string]string {
		env := map[string]string{
			"CONCORD_DISPATCH_DRIVER": "inline", "CONCORD_KEYS_DRIVER": "memory",
			"CONCORD_TRANSPORT_DRIVER": "kumomta", "CONCORD_KUMOMTA_URL": "http://kumomta:8000",
			"CONCORD_VERP_SECRETS": verpSecret,
		}
		for k, v := range extra {
			env[k] = v
		}
		return env
	}
	_, err := load(t, kumo(nil))
	require.NoError(t, err, "a development KumoMTA setup is valid without a relay address")

	cases := map[string]struct {
		env  map[string]string
		want []string
	}{
		"unknown transport":  {map[string]string{"CONCORD_TRANSPORT_DRIVER": "carrier-pigeon"}, []string{"CONCORD_TRANSPORT_DRIVER"}},
		"needs url":          {kumo(map[string]string{"CONCORD_KUMOMTA_URL": ""}), []string{"CONCORD_KUMOMTA_URL: is required"}},
		"bad url":            {kumo(map[string]string{"CONCORD_KUMOMTA_URL": "kumomta:8000"}), []string{"CONCORD_KUMOMTA_URL: must be an absolute"}},
		"needs verp secrets": {kumo(map[string]string{"CONCORD_VERP_SECRETS": ""}), []string{"CONCORD_VERP_SECRETS: is required"}},
		"short verp secret":  {kumo(map[string]string{"CONCORD_VERP_SECRETS": "short"}), []string{"CONCORD_VERP_SECRETS: must be"}},
		"two auths": {
			kumo(map[string]string{"CONCORD_KUMOMTA_TOKEN": "a", "CONCORD_KUMOMTA_USERNAME": "b"}),
			[]string{"CONCORD_KUMOMTA_TOKEN: set a bearer token"},
		},
		"zero timeout":        {kumo(map[string]string{"CONCORD_KUMOMTA_TIMEOUT": "0s"}), []string{"CONCORD_KUMOMTA_TIMEOUT"}},
		"short service token": {map[string]string{"CONCORD_SERVICE_TOKEN": "short"}, []string{"CONCORD_SERVICE_TOKEN: must be at least 32"}},
		"prod": {
			kumo(map[string]string{"CONCORD_ENV": "prod", "CONCORD_KEYS_DRIVER": "local", "CONCORD_KEYS_LOCAL_KEKS": "k"}),
			[]string{"CONCORD_KUMOMTA_URL: must be https", "CONCORD_KUMOMTA_TOKEN: or CONCORD_KUMOMTA_USERNAME", "CONCORD_SERVICE_TOKEN: is required"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := load(t, tc.env)
			require.Error(t, err)
			for _, w := range tc.want {
				assert.Contains(t, err.Error(), w)
			}
			assert.NotContains(t, err.Error(), verpSecret, "secrets never appear in errors")
		})
	}
}

func TestWireKumoMTATransport(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.DispatchDriver, cfg.TransportDriver = "inline", "kumomta"
	cfg.KumoMTAURL, cfg.VERPSecrets, cfg.KumoMTATimeout = "http://127.0.0.1:1", verpSecret, 1
	core, _ := wired(t, cfg)
	require.NotNil(t, core.Relay)

	for name, mutate := range map[string]func(*app.Config){
		"bad secrets": func(c *app.Config) { c.VERPSecrets = "short" },
		"bad url":     func(c *app.Config) { c.KumoMTAURL = "::" },
	} {
		bad := cfg
		mutate(&bad)
		d, err := app.Build(t.Context(), bad)
		require.NoError(t, err)
		_, err = app.Wire(bad, d, logging.New(io.Discard, logging.Options{}))
		require.Error(t, err, name)
	}
}
