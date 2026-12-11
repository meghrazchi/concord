package app_test

import (
	"context"
	"io"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/mailq/natstest"
)

func oauthMemoryConfig() app.Config {
	cfg := memoryConfig()
	cfg.ConsoleToken = consoleToken
	cfg.OAuthResources = "https://mcp.example.test/mcp"
	cfg.AdminToken = testAdminToken
	return cfg
}

// TestCoreRunsTheOAuthInvalidationLoopOnlyWithOAuth: the loop exists exactly
// when the authorization server does.
func TestCoreRunsTheOAuthInvalidationLoopOnlyWithOAuth(t *testing.T) {
	t.Parallel()
	withOAuth, _ := wired(t, oauthMemoryConfig())
	assert.Contains(t, withOAuth.LoopNames(), "oauth invalidation")

	withoutOAuth, _ := wired(t, memoryConfig())
	assert.NotContains(t, withoutOAuth.LoopNames(), "oauth invalidation")
}

func TestBuildOAuthInvalidationBus(t *testing.T) {
	t.Parallel()
	drivers, err := app.Build(t.Context(), memoryConfig(), nil)
	require.NoError(t, err)
	assert.NotNil(t, drivers.OAuthInvalidations, "an empty driver is the in-process bus")

	natsCfg := natsConfig(natstest.Start(t).ClientURL())
	natsCfg.InvalidationDriver = "nats"
	drivers, err = app.Build(t.Context(), natsCfg, nil)
	require.NoError(t, err)
	require.NotNil(t, drivers.OAuthInvalidations)
	require.NoError(t, drivers.Close(t.Context()))
}

// TestSuspendingAnOrganizationInvalidatesItsOAuthTokens: the organization
// life cycle drops the OAuth token cache of every replica, not only the API
// key cache.
func TestSuspendingAnOrganizationInvalidatesItsOAuthTokens(t *testing.T) {
	t.Parallel()
	cfg := oauthMemoryConfig()
	drivers, err := app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, drivers.Close(context.Background())) })
	log := logging.New(io.Discard, logging.Options{})
	core, err := app.Wire(cfg, drivers, log)
	require.NoError(t, err)
	require.NoError(t, core.Seed(t.Context(), cfg, log))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	seeded, err := core.Credentials.Authenticate(t.Context(), seedKey)
	require.NoError(t, err)

	published := make(chan model.OAuthInvalidation, 4)
	sub, err := drivers.OAuthInvalidations.Subscribe(t.Context(), func(inv model.OAuthInvalidation) { published <- inv }, func(bool) {})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Close() })

	require.NoError(t, suspend(t, srv, testAdminToken, string(seeded.OrgID)))

	require.Len(t, published, 1)
	assert.Equal(t, model.OAuthInvalidation{Scope: model.OAuthInvalidateOrg, OrgID: seeded.OrgID}, <-published)
}
