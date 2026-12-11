package worker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/mailq"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/platform/workload"
)

// instrumentation is the OpenTelemetry scope of the worker.
const instrumentation = "github.com/meghrazchi/concord/internal/worker"

// NewCoreHTTPClient returns the shared HTTP client for Mail Core calls:
// HTTP/2 with prior knowledge (h2c) for http:// URLs, negotiated for
// https://. Deadlines come from contexts.
func NewCoreHTTPClient(coreURL string) *http.Client {
	transport := &http.Transport{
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
	transport.Protocols = &p
	return &http.Client{Transport: transport}
}

// bearer returns a client interceptor that presents the service token.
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

// NewCoreClient returns the DeliveryService client authenticated with the
// service token.
func NewCoreClient(cfg *Config, opts ...connect.ClientOption) DeliveryClient {
	opts = append(opts, connect.WithInterceptors(bearer(cfg.WorkerToken)))
	return corev1connect.NewDeliveryServiceClient(workload.Wrap(NewCoreHTTPClient(cfg.CoreURL), cfg.WorkloadTokenFile), cfg.CoreURL, opts...)
}

// Setup returns the service.Setup hook of concord-worker: it connects to
// NATS, starts the lanes, registers readiness (NATS connected) and a
// shutdown hook that drains in-flight deliveries. The public HTTP handler
// serves nothing (health is on the admin port).
func Setup(cfg Config) service.Setup {
	return func(ctx context.Context, deps service.Deps) (http.Handler, error) {
		otel, err := deps.Telemetry.ConnectClientInterceptor()
		if err != nil {
			return nil, fmt.Errorf("worker: %w", err)
		}
		nc, err := mailq.Connect(cfg.conn(), deps.Logger)
		if err != nil {
			return nil, fmt.Errorf("CONCORD_NATS_URL: %w", err)
		}
		worker, err := New(Options{
			Conn: nc, Core: NewCoreClient(&cfg, connect.WithInterceptors(otel)), Config: cfg, Logger: deps.Logger,
			Meter: deps.Telemetry.Meter(instrumentation), Tracer: deps.Telemetry.Tracer(instrumentation),
		})
		if err != nil {
			nc.Close()
			return nil, err
		}
		if err := worker.Start(ctx); err != nil {
			return nil, errors.Join(err, worker.Shutdown(ctx))
		}
		deps.OnShutdown(worker.Shutdown)
		if err := deps.Health.Register("nats", worker.Ready); err != nil {
			return nil, errors.Join(fmt.Errorf("worker: register readiness: %w", err), worker.Shutdown(ctx))
		}
		deps.Logger.InfoContext(ctx, "worker ready", "lanes", cfg.laneNames())
		return http.NotFoundHandler(), nil
	}
}
