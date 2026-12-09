package inbox

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/mailstore"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/platform/telemetry"
)

func buildConfig() Config {
	secret := strings.Repeat("h", 32)
	return Config{
		CoreURL: "http://core:8080", InboxToken: strings.Repeat("t", 32), Shard: "default",
		StalwartURL: "http://stalwart:8080", StalwartUser: "admin", StalwartSecret: "s",
		HookSecret: secret, MaxMessageBytes: 1 << 20, VirusAction: "reject", ClamdAddr: "clamav:3310",
		Attachments: "none", Role: RoleAll,
	}
}

func testDeps(t *testing.T) service.Deps {
	t.Helper()
	p, err := telemetry.Setup(t.Context(), telemetry.Config{ServiceName: "concord-inbox-test"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	return service.Deps{Logger: slog.New(slog.DiscardHandler), Telemetry: p}
}

func TestBuildWiresTheParts(t *testing.T) {
	t.Parallel()
	cfg := buildConfig()
	parts, err := Build(t.Context(), &cfg, NewClients(&cfg), mailstore.NewMemory(), testDeps(t))
	require.NoError(t, err)
	assert.NotNil(t, parts.Hook)
	assert.NotNil(t, parts.Reconciler)
	assert.Equal(t, "clamav:3310", parts.Scanner.Addr)
}

func TestBuildOnlyTheRoleParts(t *testing.T) {
	t.Parallel()
	deps := testDeps(t)
	cfg := buildConfig()
	cfg.Role = RoleHook
	parts, err := Build(t.Context(), &cfg, NewClients(&cfg), nil, deps)
	require.NoError(t, err)
	assert.NotNil(t, parts.Hook)
	assert.Nil(t, parts.Reconciler)

	cfg = buildConfig()
	cfg.Role = RoleReconcile
	cfg.VirusAction = "" // hook settings are not read
	parts, err = Build(t.Context(), &cfg, NewClients(&cfg), mailstore.NewMemory(), deps)
	require.NoError(t, err)
	assert.Nil(t, parts.Hook)
	assert.Nil(t, parts.Scanner)
	assert.NotNil(t, parts.Reconciler)
}

func TestBuildRefusesBadParts(t *testing.T) {
	t.Parallel()
	deps := testDeps(t)

	cfg := buildConfig()
	cfg.VirusAction = "deliver"
	_, err := Build(t.Context(), &cfg, NewClients(&cfg), mailstore.NewMemory(), deps)
	require.ErrorContains(t, err, "virus action")

	cfg = buildConfig()
	_, err = Build(t.Context(), &cfg, NewClients(&cfg), nil, deps)
	require.ErrorContains(t, err, "Sync and Store are required")
}

func TestSetupRefusesABadStalwartURL(t *testing.T) {
	t.Parallel()
	cfg := buildConfig()
	cfg.StalwartURL = "ftp://stalwart"
	_, err := Setup(cfg)(t.Context(), testDeps(t))
	require.ErrorContains(t, err, "CONCORD_STALWART_URL")
}
