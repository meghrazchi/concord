package inbox

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/mailstore"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/platform/telemetry"
	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/backend"
	"github.com/meghrazchi/concord/internal/search/memory"
)

func buildConfig() Config {
	secret := strings.Repeat("h", 32)
	return Config{
		CoreURL: "http://core:8080", InboxToken: strings.Repeat("t", 32), Shard: "default",
		StalwartURL: "http://stalwart:8080", StalwartUser: "admin", StalwartSecret: "s",
		HookSecret: secret, MaxMessageBytes: 1 << 20, VirusAction: "reject", ClamdAddr: "clamav:3310",
		Attachments: "none", Role: RoleAll,
		Search: backend.Config{
			Driver: backend.DriverMemory, Index: "messages", TokenTTL: time.Minute, Timeout: time.Second,
			TaskTimeout: time.Second, BatchSize: 10, BatchLatency: 10 * time.Millisecond, QueueSize: 10,
		},
		IndexQueueSize: 10, IndexWorkers: 2, IndexTimeout: time.Second,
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

func TestBuildWiresSearchIndexing(t *testing.T) {
	t.Parallel()
	cfg := buildConfig()
	cfg.Role = RoleHook
	parts, err := Build(t.Context(), &cfg, NewClients(&cfg), nil, testDeps(t))
	require.NoError(t, err)
	require.NotNil(t, parts.Indexing)

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { parts.Indexing.Run(ctx); close(done) }()
	parts.Indexing.Feeder.Enqueue(ctx, search.Document{
		Ref:     search.Ref{OrgID: "org_a", MailboxID: "mbx_a", MessageID: "m1"},
		Subject: "hello", ReceivedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
	})
	index, ok := parts.Indexing.index.(*search.Instrumented)
	require.True(t, ok, "the backend is wrapped with metrics")
	memoryIndex, ok := index.MailIndex.(*memory.Index)
	require.True(t, ok)
	require.Eventually(t, func() bool { return memoryIndex.Len() == 1 }, 5*time.Second, 5*time.Millisecond,
		"a queued message reaches the index within the batch latency")
	stop()
	<-done
}

func TestBuildWithSearchOffHasNoIndexing(t *testing.T) {
	t.Parallel()
	cfg := buildConfig()
	cfg.Search.Driver = backend.DriverNone
	parts, err := Build(t.Context(), &cfg, NewClients(&cfg), mailstore.NewMemory(), testDeps(t))
	require.NoError(t, err)
	assert.Nil(t, parts.Indexing)
	assert.NotNil(t, parts.Hook, "mail is still accepted without search")
}

func TestBuildRefusesTheMemoryIndexInProduction(t *testing.T) {
	t.Parallel()
	cfg := buildConfig()
	cfg.Env = "prod"
	_, err := Build(t.Context(), &cfg, NewClients(&cfg), mailstore.NewMemory(), testDeps(t))
	require.ErrorContains(t, err, "CONCORD_SEARCH_DRIVER")
}

type unreachableIndex struct {
	search.MailIndex
	attempts chan struct{}
}

func (u *unreachableIndex) EnsureSettings(context.Context) error {
	u.attempts <- struct{}{}
	return search.ErrUnavailable
}

func TestIndexingRetriesSettingsUntilStopped(t *testing.T) {
	t.Parallel()
	index := &unreachableIndex{attempts: make(chan struct{}, 4)}
	indexing := &Indexing{index: index, logger: slog.New(slog.DiscardHandler)}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { indexing.Run(ctx); close(done) }()
	<-index.attempts
	stop()
	<-done // Run returns when stopped even though the backend never answered
}

func TestBuildWiresTheOrganizationCleanupInTheReconcileRoleOnly(t *testing.T) {
	t.Parallel()
	deps := testDeps(t)
	cfg := buildConfig()
	cfg.Role = RoleHook
	parts, err := Build(t.Context(), &cfg, NewClients(&cfg), nil, deps)
	require.NoError(t, err)
	assert.Nil(t, parts.OrgCleanup)

	cfg.Role = RoleReconcile
	parts, err = Build(t.Context(), &cfg, NewClients(&cfg), mailstore.NewMemory(), deps)
	require.NoError(t, err)
	assert.NotNil(t, parts.OrgCleanup)

	cfg.Attachments, cfg.S3Bucket = "s3", "inbound"
	cfg.Exports, cfg.ExportS3Bucket = "s3", "exports"
	parts, err = Build(t.Context(), &cfg, NewClients(&cfg), mailstore.NewMemory(), deps)
	require.NoError(t, err)
	assert.NotNil(t, parts.OrgCleanup, "it deletes the files of both stores when they are in s3")

	cfg.S3Bucket = ""
	_, err = Build(t.Context(), &cfg, NewClients(&cfg), mailstore.NewMemory(), deps)
	require.ErrorContains(t, err, "CONCORD_INBOX_ATTACHMENTS")
	cfg.S3Bucket, cfg.ExportS3Bucket = "inbound", ""
	_, err = Build(t.Context(), &cfg, NewClients(&cfg), mailstore.NewMemory(), deps)
	require.ErrorContains(t, err, "CONCORD_INBOX_EXPORTS")
}

func TestBuildWiresTheLifecycleOnlyWhenTurnedOn(t *testing.T) {
	t.Parallel()
	deps := testDeps(t)
	cfg := buildConfig()
	cfg.Role = RoleReconcile
	parts, err := Build(t.Context(), &cfg, NewClients(&cfg), mailstore.NewMemory(), deps)
	require.NoError(t, err)
	assert.Nil(t, parts.Lifecycle)

	cfg.Lifecycle, cfg.Exports = true, "none"
	cfg.StalwartMasterUser, cfg.StalwartMasterSecret = "concord-lifecycle", "master-secret-value"
	cfg.LifecycleInterval, cfg.LifecycleBatchSize, cfg.ExportMaxBytes = time.Minute, 10, 1<<20
	parts, err = Build(t.Context(), &cfg, NewClients(&cfg), mailstore.NewMemory(), deps)
	require.NoError(t, err)
	assert.NotNil(t, parts.Lifecycle)

	cfg.StalwartMasterSecret = ""
	_, err = Build(t.Context(), &cfg, NewClients(&cfg), mailstore.NewMemory(), deps)
	require.ErrorContains(t, err, "CONCORD_STALWART_MASTER_USER")

	cfg.StalwartMasterSecret, cfg.Exports, cfg.ExportS3Bucket = "master-secret-value", "s3", ""
	_, err = Build(t.Context(), &cfg, NewClients(&cfg), mailstore.NewMemory(), deps)
	require.ErrorContains(t, err, "CONCORD_INBOX_EXPORTS")
}
