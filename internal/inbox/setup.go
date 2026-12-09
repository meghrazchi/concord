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
	"github.com/meghrazchi/concord/internal/inbox/hook"
	"github.com/meghrazchi/concord/internal/inbox/mailstore"
	"github.com/meghrazchi/concord/internal/inbox/mailstore/stalwart"
	"github.com/meghrazchi/concord/internal/inbox/reconcile"
	"github.com/meghrazchi/concord/internal/inbox/reports"
	"github.com/meghrazchi/concord/internal/inbox/route"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clamav"
	"github.com/meghrazchi/concord/internal/platform/netguard"
	"github.com/meghrazchi/concord/internal/platform/service"
)

// instrumentation is the OpenTelemetry scope of concord-inbox.
const instrumentation = "github.com/meghrazchi/concord/internal/inbox"

// readyTimeout bounds the core readiness probe.
const readyTimeout = 2 * time.Second

// NewCoreHTTPClient returns the HTTP client for Mail Core calls: HTTP/2
// with prior knowledge (h2c) for http:// URLs, negotiated for https://.
// Deadlines come from contexts.
func NewCoreHTTPClient(coreURL string) *http.Client {
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConns:        100,
	}
	var p http.Protocols
	if strings.HasPrefix(coreURL, "http://") {
		p.SetUnencryptedHTTP2(true)
	} else {
		p.SetHTTP1(true)
		p.SetHTTP2(true)
	}
	tr.Protocols = &p
	return &http.Client{Transport: tr}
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
	hc := NewCoreHTTPClient(cfg.CoreURL)
	syncOpts := append([]connect.ClientOption{connect.WithInterceptors(bearer(cfg.InboxToken))}, opts...)
	ingestOpts := append([]connect.ClientOption{connect.WithInterceptors(bearer(cfg.ReportsToken))}, opts...)
	return Clients{
		Sync:   corev1connect.NewInboxSyncServiceClient(hc, cfg.CoreURL, syncOpts...),
		Ingest: corev1connect.NewFeedbackIngestServiceClient(hc, cfg.CoreURL, ingestOpts...),
	}
}

// coreReady reports whether the core answers InboxSyncService with the
// configured token (one page of one domain).
func coreReady(c corev1connect.InboxSyncServiceClient, shard string) func(context.Context) error {
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, readyTimeout)
		defer cancel()
		_, err := c.ListInboundDomains(ctx, connect.NewRequest(&corev1.ListInboundDomainsRequest{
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
	s, err := attach.NewS3(ctx, attach.S3Config{
		Endpoint: cfg.S3Endpoint, Region: cfg.S3Region, Bucket: cfg.S3Bucket, PathStyle: cfg.S3PathStyle,
	})
	if err != nil {
		return nil, fmt.Errorf("CONCORD_INBOX_ATTACHMENTS: %w", err)
	}
	return s, nil
}

// Parts are the components Setup wires; Build returns them so tests can
// inspect the wiring without listeners. Parts the role does not run are nil.
type Parts struct {
	// Hook serves Stalwart's MTA hook.
	Hook *hook.Handler
	// Reconciler drives Stalwart to the core's state.
	Reconciler *reconcile.Reconciler
	// Scanner is the clamd client.
	Scanner *clamav.Client
}

// Build constructs the components of cfg's role from cfg, the core
// clients and a mail store (unused, and may be nil, for the hook role).
// It opens no connection.
func Build(ctx context.Context, cfg *Config, c Clients, store mailstore.Store, d service.Deps) (Parts, error) {
	meter := d.Telemetry.Meter(instrumentation)
	var parts Parts
	if cfg.Hooks() {
		att, err := attachments(ctx, cfg)
		if err != nil {
			return Parts{}, err
		}
		parts.Scanner = &clamav.Client{Addr: cfg.ClamdAddr, Timeout: cfg.ClamdTimeout, MaxBytes: cfg.MaxMessageBytes}
		poster := route.New(route.Config{
			Policy: netguard.Policy{AllowPrivate: cfg.RouteAllowPrivate}, AllowHTTP: cfg.RouteAllowPrivate, Timeout: cfg.RouteTimeout,
		})
		parts.Hook, err = hook.New(hook.Options{
			Resolver: c.Sync, Ingester: c.Ingest, Scanner: parts.Scanner, Poster: poster, Attachments: att,
			Secret: cfg.HookSecret, PreviousSecret: cfg.HookSecretPrevious,
			ReportAddresses: reports.NewAddresses(cfg.ReportDomains), MaxMessageBytes: cfg.MaxMessageBytes,
			VirusAction: cfg.VirusAction, Logger: d.Logger, Meter: meter,
		})
		if err != nil {
			return Parts{}, fmt.Errorf("inbox: %w", err)
		}
	}
	if cfg.Reconciles() {
		r, err := reconcile.New(reconcile.Options{
			Sync: c.Sync, Store: store, Shard: cfg.Shard, Interval: cfg.ReconcileInterval,
			Concurrency: cfg.ReconcileConcurrency, MaxDeletes: cfg.ReconcileMaxDeletes, Logger: d.Logger, Meter: meter,
		})
		if err != nil {
			return Parts{}, fmt.Errorf("inbox: %w", err)
		}
		parts.Reconciler = r
	}
	return parts, nil
}

// Setup returns the service.Setup hook of concord-inbox for cfg's role:
// it builds the core clients and the parts the role runs, and registers
// readiness ("core"; "clamd" advisory for the hook). The reconciler role
// starts the reconcile loop (stopped on shutdown); the hook role serves
// the MTA hook on the public listener at hook.Path, which otherwise
// answers 404 to everything.
func Setup(cfg Config) service.Setup {
	return func(ctx context.Context, d service.Deps) (http.Handler, error) {
		otel, err := d.Telemetry.ConnectClientInterceptor()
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
		parts, err := Build(ctx, &cfg, clients, store, d)
		if err != nil {
			return nil, err
		}
		if err := d.Health.Register("core", coreReady(clients.Sync, cfg.Shard)); err != nil {
			return nil, fmt.Errorf("inbox: register readiness: %w", err)
		}
		mux := http.NewServeMux()
		if parts.Hook != nil {
			if err := d.Health.RegisterAdvisory("clamd", parts.Scanner.Ping); err != nil {
				return nil, fmt.Errorf("inbox: register readiness: %w", err)
			}
			mux.Handle("POST "+hook.Path, parts.Hook)
		}
		if parts.Reconciler != nil {
			d.OnShutdown(startLoop(context.WithoutCancel(ctx), parts.Reconciler.Run))
		}
		d.Logger.InfoContext(ctx, "inbox ready", "role", cfg.Role, "shard", cfg.Shard)
		return mux, nil
	}
}

// startLoop runs loop in a goroutine and returns the shutdown hook that
// cancels it and waits for it to return (or for the hook's context).
func startLoop(ctx context.Context, loop func(context.Context)) func(context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { loop(ctx) })
	return func(sctx context.Context) error {
		cancel()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
			return nil
		case <-sctx.Done():
			return fmt.Errorf("inbox: reconciler did not stop: %w", sctx.Err())
		}
	}
}
