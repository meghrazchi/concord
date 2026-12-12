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
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/config"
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

func TestSearchConfigValidation(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.TransportDriver = "smtp"
	cfg.Search.Driver = "meilisearch"
	cfg.Search.IndexKey = "indexing-key-only"
	err := cfg.Validate()
	require.Error(t, err, "the core searches, so it needs the search key")
	assert.Contains(t, err.Error(), "CONCORD_SEARCH_SEARCH_KEY")
	assert.NotContains(t, err.Error(), "indexing-key-only")

	cfg.Search.SearchKey = "search-key"
	require.NoError(t, cfg.Validate(), "the backend's own variables are checked when the configuration is loaded")
}

func TestOpenSearch(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.Search.Driver = "memory"
	cfg.Search.TokenTTL = time.Minute
	cfg.Search.Timeout = time.Second
	cfg.Search.TaskTimeout = time.Second
	cfg.Search.BatchLatency = time.Second
	cfg.Search.BatchSize = 10
	cfg.Search.QueueSize = 10
	searcher, err := app.OpenSearch(cfg, nil)
	require.NoError(t, err)
	assert.NotNil(t, searcher)

	cfg.Env = config.EnvProd
	_, err = app.OpenSearch(cfg, nil)
	require.Error(t, err, "the memory index is refused in production")
	assert.Contains(t, err.Error(), "CONCORD_SEARCH_DRIVER")

	cfg.Search.Driver = "none"
	searcher, err = app.OpenSearch(cfg, nil)
	require.NoError(t, err, "production may turn search off")
	assert.Nil(t, searcher)
}

func TestSearchMailUnavailableWithoutBackend(t *testing.T) {
	t.Parallel()
	core, _ := wired(t, memoryConfig())
	require.NoError(t, core.Seed(t.Context(), memoryConfig(), logging.New(io.Discard, logging.Options{})))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	tenant := corev1connect.NewInboxServiceClient(srv.Client(), srv.URL)
	_, err := tenant.SearchMail(t.Context(), bearer(&corev1.SearchMailRequest{Query: "anything"}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestSearchConfigFromEnvironment(t *testing.T) {
	t.Parallel()
	cfg, err := load(t, nil)
	require.NoError(t, err)
	assert.Equal(t, "memory", cfg.Search.Driver)
	assert.Equal(t, "messages", cfg.Search.Index)
	assert.Equal(t, time.Minute, cfg.Search.TokenTTL)

	meili := map[string]string{
		"CONCORD_SEARCH_DRIVER": "meilisearch", "CONCORD_SEARCH_URL": "http://meilisearch:7700",
		"CONCORD_SEARCH_SEARCH_KEY": "key", "CONCORD_SEARCH_SEARCH_KEY_UID": "uid",
	}
	cfg, err = load(t, meili)
	require.NoError(t, err)
	assert.Equal(t, "meilisearch", cfg.Search.Driver)
	assert.Equal(t, "key", cfg.Search.SearchKey)

	delete(meili, "CONCORD_SEARCH_SEARCH_KEY")
	meili["CONCORD_SEARCH_INDEX_KEY"] = "indexing-only"
	_, err = load(t, meili)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CONCORD_SEARCH_SEARCH_KEY")
}

const testRelayToken = "relay-service-token-0123456789abcdef"

func relayCall(t *testing.T, srv *httptest.Server, token string) error {
	t.Helper()
	stream := corev1connect.NewMailboxRelayServiceClient(srv.Client(), srv.URL).RelayMessage(t.Context())
	stream.RequestHeader().Set("Authorization", "Bearer "+token)
	// The send may fail when the server has already refused the stream; the
	// refusal is read from the response either way.
	_ = stream.Send(&corev1.RelayMessageRequest{Frame: &corev1.RelayMessageRequest_Envelope{Envelope: &corev1.RelayEnvelope{
		MailFrom: "nobody@unknown.example", RcptTo: []string{"bob@example.org"}, IdempotencyKey: "<1@unknown.example>",
	}}})
	_, err := stream.CloseAndReceive()
	return err
}

// TestRelayWired: with CONCORD_RELAY_TOKEN the relay service answers the relay
// token only (an unknown sender reaches the use case and is refused there),
// and no other token or tenant key opens it.
func TestRelayWired(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.InboxToken, cfg.RelayToken = testInboxToken, testRelayToken
	core, _ := wired(t, cfg)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)

	err := relayCall(t, srv, testRelayToken)
	require.Error(t, err)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "the relay token reached the use case, which refused the sender")
	for name, token := range map[string]string{"tenant key": seedKey, "inbox token": testInboxToken} {
		err := relayCall(t, srv, token)
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
	}
	sync := corev1connect.NewInboxSyncServiceClient(srv.Client(), srv.URL)
	req := connect.NewRequest(&corev1.ListInboundDomainsRequest{})
	req.Header().Set("Authorization", "Bearer "+testRelayToken)
	_, err = sync.ListInboundDomains(t.Context(), req)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "the relay token opens nothing else")
}

func TestRelayOffWithoutToken(t *testing.T) {
	t.Parallel()
	core, _ := wired(t, memoryConfig())
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(relayCall(t, srv, testRelayToken)))
}

func TestRelayConfigValidation(t *testing.T) {
	t.Parallel()
	for name, mod := range map[string]func(*app.Config){
		"short":         func(c *app.Config) { c.RelayToken = "short" },
		"worker shared": func(c *app.Config) { c.RelayToken, c.WorkerToken = testRelayToken, testRelayToken },
		"inbox shared":  func(c *app.Config) { c.RelayToken, c.InboxToken = testRelayToken, testRelayToken },
	} {
		cfg := memoryConfig()
		cfg.TransportDriver = "smtp"
		mod(&cfg)
		err := cfg.Validate()
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "CONCORD_RELAY_TOKEN", name)
		assert.NotContains(t, err.Error(), testRelayToken, name)
	}
	cfg := memoryConfig()
	cfg.TransportDriver = "smtp"
	cfg.RelayToken = testRelayToken
	require.NoError(t, cfg.Validate())
}

// TestMailScanWired: MailScanService is served with the inbox. A tenant key
// reaches the use case and is refused there (only a mailbox app password may
// scan), and an unknown app password is refused like any unknown key.
func TestMailScanWired(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	core, _ := wired(t, cfg)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	client := corev1connect.NewMailScanServiceClient(srv.Client(), srv.URL)
	scan := func(token string) error {
		stream := client.ScanMessage(t.Context())
		stream.RequestHeader().Set("Authorization", "Bearer "+token)
		_ = stream.Send(&corev1.ScanMessageRequest{Chunk: []byte("hello")})
		_, err := stream.CloseAndReceive()
		return err
	}

	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(scan(seedKey)), "a tenant key is not a mailbox")
	assert.Equal(t, connect.CodeUnauthenticated,
		connect.CodeOf(scan(authn.MailboxBearer("nobody@example.org", "abcdefgh234567abcdefgh234567abcdef"))))
}

func TestImportScanConfigValidation(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.TransportDriver = "smtp"
	cfg.ImportScanMailboxPerMinute = -1
	err := cfg.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CONCORD_IMPORT_SCAN_MAILBOX_PER_MINUTE")

	cfg = memoryConfig()
	cfg.TransportDriver = "smtp"
	cfg.ImportScanOrgPerMinute = 5
	require.NoError(t, cfg.Validate())
}
