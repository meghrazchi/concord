package app_test

import (
	"io"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

func TestConfigDNSProviders(t *testing.T) {
	t.Parallel()
	cfg, err := load(t, nil)
	require.NoError(t, err)
	assert.Equal(t, "cloudflare,hetzner", cfg.DNSProviders)
	assert.Equal(t, 20*time.Second, cfg.DNSProviderTimeout)

	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"unknown provider":   {map[string]string{"CONCORD_DNS_PROVIDERS": "cloudflare,godaddy"}, "CONCORD_DNS_PROVIDERS"},
		"duplicate provider": {map[string]string{"CONCORD_DNS_PROVIDERS": "hetzner, hetzner"}, "twice"},
		"timeout too long":   {map[string]string{"CONCORD_DNS_PROVIDER_TIMEOUT": "2m"}, "CONCORD_DNS_PROVIDER_TIMEOUT"},
		"timeout too short":  {map[string]string{"CONCORD_DNS_PROVIDER_TIMEOUT": "10ms"}, "CONCORD_DNS_PROVIDER_TIMEOUT"},
		"memory in prod": {
			map[string]string{
				"CONCORD_ENV": "prod", "CONCORD_STORE_DRIVER": "postgres", "CONCORD_RATELIMIT_DRIVER": "valkey", "CONCORD_BLOB_DRIVER": "s3",
				"CONCORD_DATABASE_URL": "postgres://concord_app@db.internal/concord",
				"CONCORD_VALKEY_URL":   "valkeys://concord:pw@valkey.internal:6380", "CONCORD_DNS_PROVIDERS": "memory",
			},
			"CONCORD_DNS_PROVIDERS",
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
	cfg, err = load(t, map[string]string{"CONCORD_DNS_PROVIDERS": " , ", "CONCORD_DNS_PROVIDER_TIMEOUT": "0s"})
	require.NoError(t, err, "the timeout is ignored when no provider is enabled")
	assert.Equal(t, " , ", cfg.DNSProviders)
}

func TestBuildDNSProviders(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.DNSProviders, cfg.DNSProviderTimeout = "cloudflare, hetzner", 10*time.Second
	drivers, err := app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	require.NotNil(t, drivers.DNSProviders)
	provs := drivers.DNSProviders.Providers()
	names := make([]string, 0, len(provs))
	for _, p := range provs {
		names = append(names, p.Name)
	}
	assert.Equal(t, []string{"cloudflare", "hetzner"}, names)

	cfg.DNSProviders = "cloudflare, hetzner, route53, digitalocean, azure"
	drivers, err = app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	names = names[:0]
	for _, p := range drivers.DNSProviders.Providers() {
		names = append(names, p.Name)
	}
	assert.Equal(t, []string{"azure", "cloudflare", "digitalocean", "hetzner", "route53"}, names, "every driver is selectable by configuration")

	cfg.DNSProviders = "memory,cloudflare"
	_, err = app.Build(t.Context(), cfg, nil)
	require.ErrorContains(t, err, "cannot be combined")
	cfg.DNSProviders = "godaddy"
	_, err = app.Build(t.Context(), cfg, nil)
	require.ErrorContains(t, err, "unknown provider")
	cfg.DNSProviders = ""
	drivers, err = app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	assert.Nil(t, drivers.DNSProviders)
}

// TestWireServesDNSProviders mounts DNSProviderService when providers and
// envelope encryption are enabled, and leaves it out otherwise.
func TestWireServesDNSProviders(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.DNSProviders, cfg.DNSProviderTimeout = "memory", 5*time.Second
	core, _ := wired(t, cfg)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	client := corev1connect.NewDNSProviderServiceClient(srv.Client(), srv.URL)
	res, err := client.ListDNSProviders(t.Context(), bearer(&corev1.ListDNSProvidersRequest{}))
	require.NoError(t, err)
	require.Len(t, res.Msg.GetProviders(), 1)
	assert.Equal(t, "memory", res.Msg.GetProviders()[0].GetName())

	noKeys := memoryConfig()
	noKeys.KeysDriver, noKeys.DNSProviders, noKeys.DevSeedDomain = "", "memory", ""
	core, logs := wired(t, noKeys)
	require.NoError(t, core.Seed(t.Context(), noKeys, logging.New(io.Discard, logging.Options{})))
	srv2 := httptest.NewServer(core.Handler)
	t.Cleanup(srv2.Close)
	_, err = corev1connect.NewDNSProviderServiceClient(srv2.Client(), srv2.URL).
		ListDNSProviders(t.Context(), bearer(&corev1.ListDNSProvidersRequest{}))
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err), "not mounted without a key manager")
	assert.Contains(t, logs.String(), "CONCORD_KEYS_DRIVER is required")
}

const dkimCredentials = `{"api_token":"canary-platform-zone-token"}`

func TestConfigDKIMZone(t *testing.T) {
	t.Parallel()
	valid := map[string]string{
		"CONCORD_DNS_PROVIDERS": "cloudflare,hetzner", "CONCORD_DNS_DKIM_ZONE": "_dk.concord.example.",
		"CONCORD_DNS_DKIM_PROVIDER": "cloudflare", "CONCORD_DNS_DKIM_CREDENTIALS": dkimCredentials,
	}
	cfg, err := load(t, valid)
	require.NoError(t, err)
	assert.Equal(t, "_dk.concord.example.", cfg.DNSDKIMZone)

	override := func(key, value string) map[string]string {
		env := map[string]string{}
		for k, v := range valid {
			env[k] = v
		}
		env[key] = value
		return env
	}
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"zone without the _dk label": {override("CONCORD_DNS_DKIM_ZONE", "dk.concord.example"), "CONCORD_DNS_DKIM_ZONE"},
		"a bare _dk label":           {override("CONCORD_DNS_DKIM_ZONE", "_dk"), "CONCORD_DNS_DKIM_ZONE"},
		"provider not enabled":       {override("CONCORD_DNS_DKIM_PROVIDER", "hetzner,route53"), "CONCORD_DNS_DKIM_PROVIDER"},
		"provider unset":             {override("CONCORD_DNS_DKIM_PROVIDER", ""), "CONCORD_DNS_DKIM_PROVIDER"},
		"credentials unset":          {override("CONCORD_DNS_DKIM_CREDENTIALS", ""), "CONCORD_DNS_DKIM_CREDENTIALS"},
		"credentials not JSON":       {override("CONCORD_DNS_DKIM_CREDENTIALS", "canary-platform-zone-token"), "CONCORD_DNS_DKIM_CREDENTIALS"},
		"provider zone elsewhere":    {override("CONCORD_DNS_DKIM_PROVIDER_ZONE", "other.example"), "CONCORD_DNS_DKIM_PROVIDER_ZONE"},
		"settings without the zone":  {map[string]string{"CONCORD_DNS_DKIM_PROVIDER": "cloudflare"}, "CONCORD_DNS_DKIM_ZONE"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := load(t, tc.env)
			require.ErrorIs(t, err, config.ErrInvalid)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), "canary-platform-zone-token", "credentials are never echoed")
		})
	}
	cfg, err = load(t, map[string]string{"CONCORD_DNS_DKIM_ZONE": " "})
	require.NoError(t, err, "a blank zone leaves delegation off")
	assert.Equal(t, " ", cfg.DNSDKIMZone)
}

func TestWireDelegatedDKIM(t *testing.T) {
	t.Parallel()
	off := memoryConfig()
	core, _ := wired(t, off)
	assert.False(t, core.Domains.Config().DelegationEnabled(), "off by default")

	cfg := memoryConfig()
	cfg.DNSProviders, cfg.DNSProviderTimeout = "memory", 5*time.Second
	cfg.DNSDKIMZone, cfg.DNSDKIMProvider, cfg.DNSDKIMCredentials = "_dk.concord.example", "memory", `{"api_token":"x"}`
	core, _ = wired(t, cfg)
	assert.Equal(t, "_dk.concord.example", core.Domains.Config().DelegatedZone)

	cfg.DNSProviders = ""
	drivers, err := app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	_, err = app.Wire(cfg, drivers, logging.New(io.Discard, logging.Options{}))
	require.ErrorContains(t, err, "CONCORD_DNS_DKIM_ZONE")
	require.NoError(t, drivers.Close(t.Context()))

	cfg.DNSProviders, cfg.DNSDKIMCredentials = "memory", `{"api_key":"x"}`
	drivers, err = app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	_, err = app.Wire(cfg, drivers, logging.New(io.Discard, logging.Options{}))
	require.ErrorContains(t, err, "CONCORD_DNS_DKIM_ZONE", "the provider refuses the credential fields")
	require.NoError(t, drivers.Close(t.Context()))
}
