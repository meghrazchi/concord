package app_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/service"
)

// seedKey is a syntactically valid live test key.
const seedKey = "concord_live_testseedkeyz_" + "abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwxya"

func memoryConfig() app.Config {
	return app.Config{
		Base:        config.Base{Env: config.EnvDev, ServiceName: "concord-core"},
		StoreDriver: "memory", RateLimitDriver: "memory", BlobDriver: "memory", KeysDriver: "memory",
		ResolverDriver: "static", ScanDriver: "noop", MaxMessageBytes: 1 << 20,
		DevSeedKey: seedKey, DevSeedDomain: "acme.test",
	}
}

func wired(t *testing.T, cfg app.Config) (*app.Core, *bytes.Buffer) {
	t.Helper()
	d, err := app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close(context.Background())) })
	var logs bytes.Buffer
	log := logging.New(&logs, logging.Options{Service: "concord-core"})
	core, err := app.Wire(cfg, d, log)
	require.NoError(t, err)
	return core, &logs
}

func bearer[T any](msg *T) *connect.Request[T] {
	req := connect.NewRequest(msg)
	req.Header().Set("Authorization", "Bearer "+seedKey)
	return req
}

// TestWireSendsThroughTheCore seeds the dev organization and sends a message
// through the mounted ConnectRPC services, as the adapters do.
func TestWireSendsThroughTheCore(t *testing.T) {
	t.Parallel()
	core, logs := wired(t, memoryConfig())
	require.NoError(t, core.Seed(t.Context(), memoryConfig(), logging.New(logs, logging.Options{})))
	require.NoError(t, core.Seed(t.Context(), memoryConfig(), logging.New(logs, logging.Options{})), "the seed is idempotent")
	assert.NotContains(t, logs.String(), "abcdefghijklmnop", "the secret is never logged")
	stop := core.Start(t.Context(), logging.New(io.Discard, logging.Options{}))
	require.NoError(t, stop(t.Context()))

	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)

	creds := corev1connect.NewCredentialServiceClient(srv.Client(), srv.URL)
	auth, err := creds.Authenticate(t.Context(), bearer(&corev1.AuthenticateRequest{}))
	require.NoError(t, err)
	assert.NotEmpty(t, auth.Msg.GetPrincipal().GetOrgId())

	_, err = creds.Authenticate(t.Context(), connect.NewRequest(&corev1.AuthenticateRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	msgs := corev1connect.NewMessageServiceClient(srv.Client(), srv.URL)
	sent, err := msgs.SendMessage(t.Context(), bearer(&corev1.SendMessageRequest{
		From: "App <app@acme.test>", To: []string{"user@example.org"},
		Subject: "Hello", Text: "Hi there", IdempotencyKey: "wire-test-1",
	}))
	require.NoError(t, err)
	require.Len(t, sent.Msg.GetRecipients(), 1)
	assert.Equal(t, corev1.RecipientStatus_RECIPIENT_STATUS_QUEUED, sent.Msg.GetRecipients()[0].GetStatus())

	got, err := msgs.GetMessage(t.Context(), bearer(&corev1.GetMessageRequest{MessageId: sent.Msg.GetMessageId()}))
	require.NoError(t, err)
	assert.Equal(t, sent.Msg.GetMessageId(), got.Msg.GetMessage().GetId())

	doms := corev1connect.NewDomainServiceClient(srv.Client(), srv.URL)
	list, err := doms.ListDomains(t.Context(), bearer(&corev1.ListDomainsRequest{}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetDomains(), 1)
	assert.Equal(t, "acme.test", list.Msg.GetDomains()[0].GetName())
}

func TestWireInlineDispatchStartsAndStopsTheRelay(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.DispatchDriver, cfg.RelayAddr, cfg.RelayTLS = "inline", "127.0.0.1:1", "none"
	core, _ := wired(t, cfg)
	require.NotNil(t, core.Relay)
	stop := core.Start(t.Context(), logging.New(io.Discard, logging.Options{}))
	done := make(chan error, 1)
	go func() { done <- stop(t.Context()) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("relay did not stop")
	}
}

func TestWireInlineDispatchErrors(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.DispatchDriver, cfg.RelayAddr, cfg.KeysDriver = "inline", "127.0.0.1:1", ""
	d, err := app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	_, err = app.Wire(cfg, d, logging.New(io.Discard, logging.Options{}))
	require.ErrorContains(t, err, "CONCORD_KEYS_DRIVER is required")

	cfg = memoryConfig()
	cfg.DispatchDriver, cfg.RelayAddr, cfg.RelayTLS = "inline", "127.0.0.1:1", "bogus"
	d, err = app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	_, err = app.Wire(cfg, d, logging.New(io.Discard, logging.Options{}))
	require.ErrorContains(t, err, "CONCORD_RELAY_")
}

func TestSeedRules(t *testing.T) {
	t.Parallel()
	core, _ := wired(t, memoryConfig())
	log := logging.New(io.Discard, logging.Options{})

	cfg := memoryConfig()
	cfg.DevSeedKey = ""
	require.NoError(t, core.Seed(t.Context(), cfg, log), "no seed key: nothing to do")

	cfg = memoryConfig()
	cfg.Env = config.EnvProd
	require.ErrorIs(t, core.Seed(t.Context(), cfg, log), app.ErrSeedInProd)

	cfg = memoryConfig()
	cfg.DevSeedKey = "concord_live_bad"
	require.ErrorContains(t, core.Seed(t.Context(), cfg, log), "CONCORD_DEV_SEED_KEY")

	cfg = memoryConfig()
	cfg.DevSeedDomain = "not a domain"
	require.ErrorContains(t, core.Seed(t.Context(), cfg, log), "dev seed")
}

func TestServiceValidation(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"local keys need keks":  {map[string]string{"CONCORD_KEYS_DRIVER": "local"}, "CONCORD_KEYS_LOCAL_KEKS"},
		"clamd needs addr":      {map[string]string{"CONCORD_SCAN_DRIVER": "clamd"}, "CONCORD_CLAMD_ADDR"},
		"inline needs relay":    {map[string]string{"CONCORD_DISPATCH_DRIVER": "inline", "CONCORD_KEYS_DRIVER": "memory"}, "CONCORD_RELAY_ADDR"},
		"inline needs keys":     {map[string]string{"CONCORD_DISPATCH_DRIVER": "inline", "CONCORD_RELAY_ADDR": "x:25"}, "CONCORD_KEYS_DRIVER"},
		"small max size":        {map[string]string{"CONCORD_MAX_MESSAGE_BYTES": "10"}, "CONCORD_MAX_MESSAGE_BYTES"},
		"seed domain needs key": {map[string]string{"CONCORD_DEV_SEED_DOMAIN": "acme.test"}, "CONCORD_DEV_SEED_DOMAIN"},
		"unknown resolver":      {map[string]string{"CONCORD_RESOLVER_DRIVER": "x"}, "CONCORD_RESOLVER_DRIVER"},
		"unknown verify mode":   {map[string]string{"CONCORD_DNS_VERIFY_MODE": "x"}, "CONCORD_DNS_VERIFY_MODE"},
		"authoritative static":  {map[string]string{"CONCORD_DNS_VERIFY_MODE": "authoritative", "CONCORD_RESOLVER_DRIVER": "static"}, "CONCORD_DNS_VERIFY_MODE"},
		"prod rules": {map[string]string{
			"CONCORD_ENV": "prod", "CONCORD_DISPATCH_DRIVER": "inline", "CONCORD_RELAY_ADDR": "x:25", "CONCORD_RELAY_TLS": "none",
			"CONCORD_KEYS_DRIVER": "local", "CONCORD_KEYS_LOCAL_KEKS": "k", "CONCORD_RESOLVER_DRIVER": "static",
			"CONCORD_DEV_SEED_KEY": seedKey, "CONCORD_WEBHOOK_ALLOW_INSECURE": "true",
		}, "CONCORD_RELAY_TLS"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := load(t, tc.env)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			if name == "prod rules" {
				assert.Contains(t, err.Error(), "CONCORD_RESOLVER_DRIVER")
				assert.Contains(t, err.Error(), "CONCORD_DEV_SEED_KEY")
				assert.Contains(t, err.Error(), "CONCORD_WEBHOOK_ALLOW_INSECURE")
			}
		})
	}
}

func runCmd(t *testing.T, env map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	full := baseEnv()
	for k, v := range env {
		full[k] = v
	}
	code = app.Main(t.Context(), app.Options{
		Program: service.Program{Environ: full, Stdout: &out, Stderr: &errOut},
		Args:    args,
	})
	return code, out.String(), errOut.String()
}

func TestCommands(t *testing.T) {
	t.Parallel()
	code, out, _ := runCmd(t, nil, "help")
	assert.Equal(t, 0, code)
	assert.Contains(t, out, "concord-core migrate")

	code, _, errOut := runCmd(t, nil, "frobnicate")
	assert.Equal(t, 2, code)
	assert.Contains(t, errOut, `unknown command "frobnicate"`)

	code, _, errOut = runCmd(t, nil, "migrate", "down")
	assert.Equal(t, 2, code)
	assert.Contains(t, errOut, "only \"migrate up\"")

	code, _, errOut = runCmd(t, nil, "migrate")
	assert.Equal(t, 2, code)
	assert.Contains(t, errOut, "CONCORD_DATABASE_URL: is required")

	code, _, errOut = runCmd(t, map[string]string{"CONCORD_DATABASE_URL": unreachable}, "migrate", "up")
	assert.Equal(t, service.ExitRuntime, code)
	assert.NotContains(t, errOut, "pw@", "the DSN is never printed")

	code, _, errOut = runCmd(t, nil, "bootstrap")
	assert.Equal(t, 2, code)
	assert.Contains(t, errOut, "-slug is required")

	code, _, _ = runCmd(t, nil, "bootstrap", "-nope")
	assert.Equal(t, 2, code)

	code, _, errOut = runCmd(t, unbuildableKeysEnv(), "bootstrap", "-slug", "acme")
	assert.Equal(t, service.ExitRuntime, code)
	assert.Contains(t, errOut, "CONCORD_KEYS_TRANSIT_*")

	code, out, errOut = runCmd(t, map[string]string{"CONCORD_KEYS_DRIVER": "memory"}, "bootstrap", "-slug", "acme", "-name", "Acme")
	require.Equal(t, 0, code, errOut)
	assert.Contains(t, out, "key (shown once")
	assert.Contains(t, out, "concord_live_")

	code, _, errOut = runCmd(t, map[string]string{"CONCORD_KEYS_DRIVER": "memory"}, "bootstrap", "-slug", "Bad Slug!")
	assert.Equal(t, service.ExitRuntime, code)
	assert.NotEmpty(t, errOut)
}

func TestMainServesRPC(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	public := make(chan net.Addr, 1)
	env := baseEnv()
	env["CONCORD_KEYS_DRIVER"] = "memory"
	env["CONCORD_RESOLVER_DRIVER"] = "static"
	env["CONCORD_DEV_SEED_KEY"] = seedKey
	env["CONCORD_DEV_SEED_DOMAIN"] = "acme.test"
	code := make(chan int, 1)
	go func() {
		code <- app.Main(ctx, app.Options{Program: service.Program{
			Environ: env, Stdout: io.Discard,
			OnListening: func(p, _ net.Addr) { public <- p },
		}})
	}()
	var url string
	select {
	case a := <-public:
		url = "http://" + a.String()
	case c := <-code:
		t.Fatalf("concord-core exited with %d before listening", c)
	}
	creds := corev1connect.NewCredentialServiceClient(http.DefaultClient, url) // shared-transport-ok: the requests go to the app's real listener, not an httptest server
	res, err := creds.Authenticate(t.Context(), bearer(&corev1.AuthenticateRequest{}))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(res.Msg.GetPrincipal().GetOrgId(), "org_"))
	cancel()
	assert.Equal(t, service.ExitOK, <-code)
}

func TestMainSeedFailureClosesDrivers(t *testing.T) {
	t.Parallel()
	env := baseEnv()
	env["CONCORD_DEV_SEED_KEY"] = "concord_live_bad"
	var logs bytes.Buffer
	code := app.Main(t.Context(), app.Options{Program: service.Program{Environ: env, Stdout: &logs}})
	assert.Equal(t, service.ExitRuntime, code)
	assert.Contains(t, logs.String(), "CONCORD_DEV_SEED_KEY")
}

// TestWireRunsTheDNSReconciler checks that the reconciler is wired when
// enabled and that Start and stop run it.
func TestWireRunsTheDNSReconciler(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.DNSReconcile = true
	cfg.DNSReconcileActiveInterval = 12 * time.Hour
	core, _ := wired(t, cfg)
	require.NotNil(t, core.Reconciler)
	assert.Equal(t, 12*time.Hour, core.Reconciler.Config().ActiveInterval)
	stop := core.Start(t.Context(), logging.New(io.Discard, logging.Options{}))
	require.NoError(t, stop(t.Context()))

	var logs bytes.Buffer
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(&logs, logging.Options{})))
	assert.Contains(t, logs.String(), "CONCORD_DNS_RECONCILE=false", "a seed domain that cannot resolve would degrade")

	off, _ := wired(t, memoryConfig())
	assert.Nil(t, off.Reconciler, "disabled by CONCORD_DNS_RECONCILE=false")

	bad := memoryConfig()
	bad.DNSReconcile = true
	bad.DNSReconcileRetryMin = 2 * time.Hour
	d, err := app.Build(t.Context(), bad, nil)
	require.NoError(t, err)
	_, err = app.Wire(bad, d, logging.New(io.Discard, logging.Options{}))
	require.ErrorIs(t, err, model.ErrInvalid)
}

// TestWireRunsTheUsageAggregator checks that the aggregator is wired when
// enabled, that Start and stop run it, and that UsageService is served.
func TestWireRunsTheUsageAggregator(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.UsageAggregator = true
	cfg.UsageAggregatorInterval = 5 * time.Second
	core, _ := wired(t, cfg)
	require.NotNil(t, core.Usage)
	require.NotNil(t, core.Aggregator)
	assert.Equal(t, 5*time.Second, core.Aggregator.Config().Interval)
	stop := core.Start(t.Context(), logging.New(io.Discard, logging.Options{}))
	require.NoError(t, stop(t.Context()))

	off, _ := wired(t, memoryConfig())
	assert.Nil(t, off.Aggregator, "disabled by CONCORD_USAGE_AGGREGATOR=false")
	assert.NotNil(t, off.Usage, "the read side is always served")

	bad := memoryConfig()
	bad.UsageAggregator = true
	bad.UsageAggregatorBatch = -5
	d, err := app.Build(t.Context(), bad, nil)
	require.NoError(t, err)
	_, err = app.Wire(bad, d, logging.New(io.Discard, logging.Options{}))
	require.ErrorIs(t, err, model.ErrInvalid)
}

// TestWireRunsTheBodyPurge checks that the body purge job is wired when
// enabled and that Start and stop run it.
func TestWireRunsTheBodyPurge(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.BodyPurge = true
	cfg.BodyPurgeInterval = 5 * time.Second
	core, _ := wired(t, cfg)
	require.NotNil(t, core.Purger)
	assert.Equal(t, 5*time.Second, core.Purger.Config().Interval)
	assert.Equal(t, 500, core.Purger.Config().BatchSize)
	stop := core.Start(t.Context(), logging.New(io.Discard, logging.Options{}))
	require.NoError(t, stop(t.Context()))

	off, _ := wired(t, memoryConfig())
	assert.Nil(t, off.Purger, "disabled by CONCORD_BODY_PURGE=false")

	bad := memoryConfig()
	bad.BodyPurge = true
	bad.BodyPurgeBatch = -5
	d, err := app.Build(t.Context(), bad, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close(context.Background())) })
	_, err = app.Wire(bad, d, logging.New(io.Discard, logging.Options{}))
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestWireReputation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inv := dir + "/inventory.json"
	require.NoError(t, os.WriteFile(inv, []byte(`{"schedule": {"daily_caps": [5, 10]},
		"ips": [{"ip": "192.0.2.10", "pool": "probation", "hostname": "pr1.mta.example.net"}]}`), 0o600))
	cfg := memoryConfig()
	cfg.EgressInventoryFile = inv
	cfg.ReputationHalfOpenHourlyLimit = 7
	core, _ := wired(t, cfg)
	require.NotNil(t, core.Reputation)
	require.NotNil(t, core.Warmup)
	assert.Equal(t, 7, core.Reputation.Config().HalfOpenHourlyLimit)
	assert.Equal(t, []int{5, 10}, core.Warmup.Schedule().DailyCaps)
	_, _, err := core.Warmup.DailyCap(t.Context(), model.PoolProbation)
	require.ErrorIs(t, err, model.ErrUnavailable, "fail closed until the declared inventory is synced")

	stop := core.Start(t.Context(), logging.New(io.Discard, logging.Options{}))
	require.Eventually(t, func() bool {
		c, limited, err := core.Warmup.DailyCap(t.Context(), model.PoolProbation)
		return err == nil && limited && c == 5
	}, 5*time.Second, 10*time.Millisecond, "the reputation loop syncs the inventory")
	require.NoError(t, stop(t.Context()))

	for name, content := range map[string]string{"missing": "", "invalid": `{"ips": [{"ip": "x"}]}`} {
		bad := memoryConfig()
		bad.EgressInventoryFile = dir + "/" + name + ".json"
		if content != "" {
			require.NoError(t, os.WriteFile(bad.EgressInventoryFile, []byte(content), 0o600))
		}
		d, err := app.Build(t.Context(), bad, nil)
		require.NoError(t, err)
		_, err = app.Wire(bad, d, logging.New(io.Discard, logging.Options{}))
		require.ErrorContains(t, err, "CONCORD_EGRESS_INVENTORY_FILE", name)
		require.NoError(t, d.Close(t.Context()))
	}

	none, _ := wired(t, memoryConfig())
	_, limited, err := none.Warmup.DailyCap(t.Context(), model.PoolTx)
	require.NoError(t, err)
	assert.False(t, limited, "no inventory: no warmup caps")
}
