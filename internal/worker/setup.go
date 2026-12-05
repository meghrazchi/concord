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
	"connectrpc.com/otelconnect"

	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/mailq"
	"github.com/meghrazchi/concord/internal/platform/service"
)

// instrumentation is the OpenTelemetry scope of the worker.
const instrumentation = "github.com/meghrazchi/concord/internal/worker"

// NewCoreHTTPClient returns the shared HTTP client for Mail Core calls:
// HTTP/2 with prior knowledge (h2c) for http:// URLs, negotiated for
// https://. Deadlines come from contexts.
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
	return corev1connect.NewDeliveryServiceClient(NewCoreHTTPClient(cfg.CoreURL), cfg.CoreURL, opts...)
}

// Setup returns the service.Setup hook of concord-worker: it connects to
// NATS, starts the lanes, registers readiness (NATS connected) and a
// shutdown hook that drains in-flight deliveries. The public HTTP handler
// serves nothing (health is on the admin port).
func Setup(cfg Config) service.Setup {
	return func(ctx context.Context, d service.Deps) (http.Handler, error) {
		otel, err := otelconnect.NewInterceptor(
			otelconnect.WithTracerProvider(d.Telemetry.TracerProvider()),
			otelconnect.WithMeterProvider(d.Telemetry.MeterProvider()),
			otelconnect.WithPropagator(d.Telemetry.Propagator()),
		)
		if err != nil {
			return nil, fmt.Errorf("worker: otel interceptor: %w", err)
		}
		nc, err := mailq.Connect(cfg.conn(), d.Logger)
		if err != nil {
			return nil, fmt.Errorf("CONCORD_NATS_URL: %w", err)
		}
		w, err := New(Options{
			Conn: nc, Core: NewCoreClient(&cfg, connect.WithInterceptors(otel)), Config: cfg, Logger: d.Logger,
			Meter: d.Telemetry.Meter(instrumentation), Tracer: d.Telemetry.Tracer(instrumentation),
		})
		if err != nil {
			nc.Close()
			return nil, err
		}
		if err := w.Start(ctx); err != nil {
			return nil, errors.Join(err, w.Shutdown(ctx))
		}
		d.OnShutdown(w.Shutdown)
		if err := d.Health.Register("nats", w.Ready); err != nil {
			return nil, errors.Join(fmt.Errorf("worker: register readiness: %w", err), w.Shutdown(ctx))
		}
		d.Logger.InfoContext(ctx, "worker ready", "lanes", cfg.laneNames())
		return http.NotFoundHandler(), nil
	}
}
