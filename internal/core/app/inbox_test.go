package app_test

import (
	"io"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

const testInboxToken = "inbox-service-token-0123456789abcdef"

// TestInboxWired: with CONCORD_INBOX_TOKEN the sync service answers the
// inbox token only, and the tenant InboxService answers tenant keys.
func TestInboxWired(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.InboxToken = testInboxToken
	core, _ := wired(t, cfg)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	ctx := t.Context()

	sync := corev1connect.NewInboxSyncServiceClient(srv.Client(), srv.URL)
	list := func(token string) error {
		req := connect.NewRequest(&corev1.ListInboundDomainsRequest{})
		req.Header().Set("Authorization", "Bearer "+token)
		_, err := sync.ListInboundDomains(ctx, req)
		return err
	}
	require.NoError(t, list(testInboxToken))
	require.Error(t, list(seedKey), "a tenant key cannot reach the sync service")

	tenant := corev1connect.NewInboxServiceClient(srv.Client(), srv.URL)
	domains := corev1connect.NewDomainServiceClient(srv.Client(), srv.URL)
	doms, err := domains.ListDomains(ctx, bearer(&corev1.ListDomainsRequest{}))
	require.NoError(t, err)
	require.NotEmpty(t, doms.Msg.GetDomains())
	_, err = tenant.GetInboundSettings(ctx, bearer(&corev1.GetInboundSettingsRequest{DomainId: doms.Msg.GetDomains()[0].GetId()}))
	require.NoError(t, err)
	req := connect.NewRequest(&corev1.GetInboundSettingsRequest{DomainId: doms.Msg.GetDomains()[0].GetId()})
	req.Header().Set("Authorization", "Bearer "+testInboxToken)
	_, err = tenant.GetInboundSettings(ctx, req)
	require.Error(t, err, "the inbox token opens no tenant service")
}

func TestInboxSyncOffWithoutToken(t *testing.T) {
	t.Parallel()
	core, _ := wired(t, memoryConfig())
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	sync := corev1connect.NewInboxSyncServiceClient(srv.Client(), srv.URL)
	req := connect.NewRequest(&corev1.ListInboundDomainsRequest{})
	req.Header().Set("Authorization", "Bearer "+testInboxToken)
	_, err := sync.ListInboundDomains(t.Context(), req)
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
}

func TestInboxConfigValidation(t *testing.T) {
	t.Parallel()
	for name, mod := range map[string]func(*app.Config){
		"short":         func(c *app.Config) { c.InboxToken = "short" },
		"worker shared": func(c *app.Config) { c.InboxToken, c.WorkerToken = testInboxToken, testInboxToken },
		"reports shared": func(c *app.Config) {
			c.InboxToken, c.ReportsToken, c.ReportTokenSecrets = testReportsToken, testReportsToken, testReportSecret
		},
	} {
		cfg := memoryConfig()
		cfg.TransportDriver = "smtp"
		mod(&cfg)
		err := cfg.Validate()
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "CONCORD_INBOX_TOKEN", name)
		assert.NotContains(t, err.Error(), testInboxToken, name)
	}
	cfg := memoryConfig()
	cfg.TransportDriver = "smtp"
	cfg.InboxToken = testInboxToken
	require.NoError(t, cfg.Validate())
}
