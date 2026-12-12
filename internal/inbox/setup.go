package inbox

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/inbox/attach"
	"github.com/meghrazchi/concord/internal/inbox/export"
	"github.com/meghrazchi/concord/internal/inbox/hook"
	"github.com/meghrazchi/concord/internal/inbox/lifecycle"
	"github.com/meghrazchi/concord/internal/inbox/mailread/jmap"
	"github.com/meghrazchi/concord/internal/inbox/mailstore"
	"github.com/meghrazchi/concord/internal/inbox/mailstore/stalwart"
	"github.com/meghrazchi/concord/internal/inbox/orgcleanup"
	"github.com/meghrazchi/concord/internal/inbox/reconcile"
	"github.com/meghrazchi/concord/internal/inbox/reports"
	"github.com/meghrazchi/concord/internal/inbox/route"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clamav"
	"github.com/meghrazchi/concord/internal/platform/netguard"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/platform/workload"
	"github.com/meghrazchi/concord/internal/search"
)

// instrumentation is the OpenTelemetry scope of concord-inbox.
const instrumentation = "github.com/meghrazchi/concord/internal/inbox"

// readyTimeout bounds the core readiness probe.
const readyTimeout = 2 * time.Second

// NewCoreHTTPClient returns the HTTP client for Mail Core calls: HTTP/2
// with prior knowledge (h2c) for http:// URLs, negotiated for https://.
// Deadlines come from contexts.
func NewCoreHTTPClient(coreURL string) *http.Client {
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConns:        100,
	}
	var protocols http.Protocols
	if strings.HasPrefix(coreURL, "http://") {
		protocols.SetUnencryptedHTTP2(true)
	} else {
		protocols.SetHTTP1(true)
		protocols.SetHTTP2(true)
	}
	transport.Protocols = &protocols
	return &http.Client{Transport: transport}
}

// bearer returns a client interceptor that presents a service token.
func bearer(token string) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if req.Spec().IsClient {
				authn.SetBearerToken(req.Header(), token)
			}
			return next(ctx, req)
		}
	}
}

// Clients are the Mail Core clients of concord-inbox, each with its own
// service token.
type Clients struct {
	// Sync is InboxSyncService (CONCORD_INBOX_TOKEN).
	Sync corev1connect.InboxSyncServiceClient
	// Ingest is FeedbackIngestService (CONCORD_REPORTS_TOKEN).
	Ingest corev1connect.FeedbackIngestServiceClient
}

// NewClients builds the core clients; opts are added to both (telemetry).
func NewClients(cfg *Config, opts ...connect.ClientOption) Clients {
	httpClient := workload.Wrap(NewCoreHTTPClient(cfg.CoreURL), cfg.WorkloadTokenFile)
	syncOpts := append([]connect.ClientOption{connect.WithInterceptors(bearer(cfg.InboxToken))}, opts...)
	ingestOpts := append([]connect.ClientOption{connect.WithInterceptors(bearer(cfg.ReportsToken))}, opts...)
	return Clients{
		Sync:   corev1connect.NewInboxSyncServiceClient(httpClient, cfg.CoreURL, syncOpts...),
		Ingest: corev1connect.NewFeedbackIngestServiceClient(httpClient, cfg.CoreURL, ingestOpts...),
	}
}

// coreReady reports whether the core answers InboxSyncService with the
// configured token (one page of one domain).
func coreReady(syncClient corev1connect.InboxSyncServiceClient, shard string) func(context.Context) error {
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, readyTimeout)
		defer cancel()
		_, err := syncClient.ListInboundDomains(ctx, connect.NewRequest(&corev1.ListInboundDomainsRequest{
			Shard: shard, Page: &corev1.PageRequest{PageSize: 1},
		}))
		if err != nil {
			return errors.New("inbox: the core does not answer InboxSyncService")
		}
		return nil
	}
}

// attachments builds the attachment store of CONCORD_INBOX_ATTACHMENTS.
func attachments(ctx context.Context, cfg *Config) (attach.Store, error) {
	if cfg.Attachments != attach.DriverS3 {
		return attach.None{}, nil
	}
	store, err := attach.NewS3(ctx, attach.S3Config{
		Endpoint: cfg.S3Endpoint, Region: cfg.S3Region, Bucket: cfg.S3Bucket, PathStyle: cfg.S3PathStyle,
	})
	if err != nil {
		return nil, fmt.Errorf("CONCORD_INBOX_ATTACHMENTS: %w", err)
	}
	return store, nil
}

// Parts are the components Setup wires; Build returns them so tests can
// inspect the wiring without listeners. Parts the role does not run are nil.
type Parts struct {
	// Hook serves Stalwart's MTA hook.
	Hook *hook.Handler
	// Reconciler drives Stalwart to the core's state.
	Reconciler *reconcile.Reconciler
	// Lifecycle runs the retention purge, erase requests and exports; nil
	// unless the reconcile role has CONCORD_INBOX_LIFECYCLE on.
	Lifecycle *lifecycle.Worker
	// OrgCleanup removes what is kept about organizations the core purged
	// (search documents, attachments, exports); nil unless the role
	// reconciles.
	OrgCleanup *orgcleanup.Worker
	// Scanner is the clamd client.
	Scanner *clamav.Client
	// Indexing feeds the search index with delivered messages; nil when
	// CONCORD_SEARCH_DRIVER=none or the role has no hook.
	Indexing *Indexing
}

// Build constructs the components of cfg's role from cfg, the core
// clients and a mail store (unused, and may be nil, for the hook role).
// It opens no connection.
func Build(ctx context.Context, cfg *Config, clients Clients, store mailstore.Store, deps service.Deps) (Parts, error) {
	meter := deps.Telemetry.Meter(instrumentation)
	var parts Parts
	var index search.MailIndex
	if cfg.Hooks() || cfg.Reconciles() {
		var err error
		if index, err = openSearchIndex(cfg, deps.Telemetry.MeterProvider()); err != nil {
			return Parts{}, err
		}
	}
	if cfg.Hooks() {
		attachmentStore, err := attachments(ctx, cfg)
		if err != nil {
			return Parts{}, err
		}
		parts.Scanner = &clamav.Client{Addr: cfg.ClamdAddr, Timeout: cfg.ClamdTimeout, MaxBytes: cfg.MaxMessageBytes}
		poster := route.New(route.Config{
			Policy: netguard.Policy{AllowPrivate: cfg.RouteAllowPrivate}, AllowHTTP: cfg.RouteAllowPrivate, Timeout: cfg.RouteTimeout,
		})
		hookOptions := hook.Options{
			Resolver: clients.Sync, Ingester: clients.Ingest, Scanner: parts.Scanner, Poster: poster, Attachments: attachmentStore,
			Secret: cfg.HookSecret, PreviousSecret: cfg.HookSecretPrevious,
			ReportAddresses: reports.NewAddresses(cfg.ReportDomains), MaxMessageBytes: cfg.MaxMessageBytes,
			VirusAction: cfg.VirusAction, Logger: deps.Logger, Meter: meter,
		}
		if parts.Indexing, err = newIndexing(cfg, index, deps); err != nil {
			return Parts{}, err
		}
		if parts.Indexing != nil {
			hookOptions.Indexer = parts.Indexing.Feeder
		}
		if parts.Hook, err = hook.New(hookOptions); err != nil {
			return Parts{}, fmt.Errorf("inbox: %w", err)
		}
	}
	if cfg.Reconciles() {
		if err := buildReconcileParts(ctx, cfg, clients, store, index, deps, &parts); err != nil {
			return Parts{}, err
		}
	}
	return parts, nil
}

// buildReconcileParts builds what the reconcile role runs into parts: the
// reconciler and, when turned on, the mailbox lifecycle worker.
func buildReconcileParts(ctx context.Context, cfg *Config, clients Clients, store mailstore.Store, index search.MailIndex, deps service.Deps, parts *Parts) error {
	options := reconcile.Options{
		Sync: clients.Sync, Store: store, Shard: cfg.Shard, Interval: cfg.ReconcileInterval,
		Concurrency: cfg.ReconcileConcurrency, MaxDeletes: cfg.ReconcileMaxDeletes, Logger: deps.Logger,
		Meter: deps.Telemetry.Meter(instrumentation),
	}
	if index != nil {
		options.Search = index // a deleted mailbox's documents are erased before its account
	}
	if cfg.SharedMailboxes {
		sharer, err := stalwart.NewSharer(stalwart.SharerConfig{URL: cfg.StalwartURL, MasterUser: cfg.StalwartMasterUser, MasterSecret: cfg.StalwartMasterSecret})
		if err != nil {
			return fmt.Errorf("inbox: CONCORD_INBOX_SHARED_MAILBOXES: %w", err)
		}
		options.Sharer, options.ShareRefresh = sharer, cfg.ShareRefresh
	}
	reconciler, err := reconcile.New(options)
	if err != nil {
		return fmt.Errorf("inbox: %w", err)
	}
	parts.Reconciler = reconciler
	if parts.OrgCleanup, err = newOrgCleanup(ctx, cfg, clients, index, deps); err != nil {
		return err
	}
	if cfg.Lifecycle {
		if parts.Lifecycle, err = newLifecycle(ctx, cfg, clients, index, deps); err != nil {
			return err
		}
	}
	return nil
}

// newOrgCleanup builds the worker that removes the data of purged
// organizations: search documents, and the files of the attachment and export
// stores that are in s3. It opens no connection.
func newOrgCleanup(ctx context.Context, cfg *Config, clients Clients, index search.MailIndex, deps service.Deps) (*orgcleanup.Worker, error) {
	options := orgcleanup.Options{Sync: clients.Sync, Logger: deps.Logger, Meter: deps.Telemetry.Meter(instrumentation)}
	if index != nil {
		options.Search = index
	}
	if cfg.Attachments == attach.DriverS3 {
		store, err := attach.NewS3(ctx, attach.S3Config{
			Endpoint: cfg.S3Endpoint, Region: cfg.S3Region, Bucket: cfg.S3Bucket, PathStyle: cfg.S3PathStyle,
		})
		if err != nil {
			return nil, fmt.Errorf("CONCORD_INBOX_ATTACHMENTS: %w", err)
		}
		options.Attachments = store
	}
	if cfg.Exports == export.DriverS3 {
		store, err := export.NewS3(ctx, attach.S3Config{
			Endpoint: cfg.S3Endpoint, Region: cfg.S3Region, Bucket: cfg.ExportS3Bucket, PathStyle: cfg.S3PathStyle,
		})
		if err != nil {
			return nil, fmt.Errorf("CONCORD_INBOX_EXPORTS: %w", err)
		}
		options.Exports = store
	}
	worker, err := orgcleanup.New(options)
	if err != nil {
		return nil, fmt.Errorf("inbox: %w", err)
	}
	return worker, nil
}

// newLifecycle builds the mailbox lifecycle worker: it reads and destroys
// mail over JMAP as the master user, erases from the search index and stores
// exports in the configured store. It opens no connection.
func newLifecycle(ctx context.Context, cfg *Config, clients Clients, index search.MailIndex, deps service.Deps) (*lifecycle.Worker, error) {
	mail, err := jmap.New(jmap.Config{URL: cfg.StalwartURL, MasterUser: cfg.StalwartMasterUser, MasterSecret: cfg.StalwartMasterSecret})
	if err != nil {
		return nil, fmt.Errorf("inbox: CONCORD_STALWART_MASTER_USER and CONCORD_STALWART_MASTER_SECRET: %w", err)
	}
	exports := export.Store(export.None{})
	if cfg.Exports == export.DriverS3 {
		s3Store, err := export.NewS3(ctx, attach.S3Config{
			Endpoint: cfg.S3Endpoint, Region: cfg.S3Region, Bucket: cfg.ExportS3Bucket, PathStyle: cfg.S3PathStyle,
		})
		if err != nil {
			return nil, fmt.Errorf("CONCORD_INBOX_EXPORTS: %w", err)
		}
		exports = s3Store
	}
	options := lifecycle.Options{
		Sync: clients.Sync, Reader: mail, Destroyer: mail, Exports: exports, Shard: cfg.Shard,
		Interval: cfg.LifecycleInterval, BatchSize: cfg.LifecycleBatchSize, MaxExportBytes: cfg.ExportMaxBytes,
		Logger: deps.Logger, Meter: deps.Telemetry.Meter(instrumentation),
	}
	if index != nil {
		options.Search = index
	}
	worker, err := lifecycle.New(options)
	if err != nil {
		return nil, fmt.Errorf("inbox: %w", err)
	}
	return worker, nil
}

// Setup returns the service.Setup hook of concord-inbox for cfg's role:
// it builds the core clients and the parts the role runs, and registers
// readiness ("core"; "clamd" advisory for the hook). The reconciler role
// starts the reconcile loop (stopped on shutdown); the hook role serves
// the MTA hook on the public listener at hook.Path, which otherwise
// answers 404 to everything.
func Setup(cfg Config) service.Setup {
	return func(ctx context.Context, deps service.Deps) (http.Handler, error) {
		otel, err := deps.Telemetry.ConnectClientInterceptor()
		if err != nil {
			return nil, fmt.Errorf("inbox: %w", err)
		}
		clients := NewClients(&cfg, connect.WithInterceptors(otel))
		var store mailstore.Store
		if cfg.Reconciles() {
			store, err = stalwart.New(stalwart.Config{URL: cfg.StalwartURL, User: cfg.StalwartUser, Secret: cfg.StalwartSecret})
			if err != nil {
				return nil, fmt.Errorf("CONCORD_STALWART_URL: %w", err)
			}
		}
		parts, err := Build(ctx, &cfg, clients, store, deps)
		if err != nil {
			return nil, err
		}
		if err := deps.Health.Register("core", coreReady(clients.Sync, cfg.Shard)); err != nil {
			return nil, fmt.Errorf("inbox: register readiness: %w", err)
		}
		mux := http.NewServeMux()
		if parts.Hook != nil {
			if err := deps.Health.RegisterAdvisory("clamd", parts.Scanner.Ping); err != nil {
				return nil, fmt.Errorf("inbox: register readiness: %w", err)
			}
			mux.Handle("POST "+hook.Path, parts.Hook)
		}
		startLoops(ctx, deps, parts)
		deps.Logger.InfoContext(ctx, "inbox ready", "role", cfg.Role, "shard", cfg.Shard)
		return mux, nil
	}
}

// startLoops starts the background loops of the parts the role runs; each
// is stopped on shutdown.
func startLoops(ctx context.Context, deps service.Deps, parts Parts) {
	loops := []func(context.Context){}
	if parts.Reconciler != nil {
		loops = append(loops, parts.Reconciler.Run)
	}
	if parts.OrgCleanup != nil {
		loops = append(loops, parts.OrgCleanup.Run)
	}
	if parts.Lifecycle != nil {
		loops = append(loops, parts.Lifecycle.Run)
	}
	if parts.Indexing != nil {
		loops = append(loops, parts.Indexing.Run)
	}
	for _, loop := range loops {
		deps.OnShutdown(startLoop(context.WithoutCancel(ctx), loop))
	}
}

// startLoop runs loop in a goroutine and returns the shutdown hook that
// cancels it and waits for it to return (or for the hook's context).
func startLoop(ctx context.Context, loop func(context.Context)) func(context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { loop(ctx) })
	return func(shutdownCtx context.Context) error {
		cancel()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
			return nil
		case <-shutdownCtx.Done():
			return fmt.Errorf("inbox: reconciler did not stop: %w", shutdownCtx.Err())
		}
	}
}
