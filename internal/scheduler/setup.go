package scheduler

import (
	"context"
	"fmt"
	"net/http"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/internal/platform/service"
)

// instrumentation is the OpenTelemetry scope of the scheduler.
const instrumentation = "github.com/meghrazchi/concord/internal/scheduler"

// Setup returns the service.Setup hook of concord-scheduler: it starts the
// poll loop, registers readiness (the core answers claims) and a shutdown
// hook that stops claiming and drains the runs in flight. The public HTTP
// handler serves nothing (health is on the admin port).
func Setup(cfg Config) service.Setup {
	return func(ctx context.Context, deps service.Deps) (http.Handler, error) {
		otel, err := deps.Telemetry.ConnectClientInterceptor()
		if err != nil {
			return nil, fmt.Errorf("scheduler: %w", err)
		}
		scheduler, err := New(Options{
			Core: NewCoreClient(&cfg, connect.WithInterceptors(otel)), Config: cfg, Logger: deps.Logger,
			Meter: deps.Telemetry.Meter(instrumentation),
		})
		if err != nil {
			return nil, err
		}
		if err := deps.Health.Register("core", scheduler.Ready); err != nil {
			return nil, fmt.Errorf("scheduler: register readiness: %w", err)
		}
		scheduler.Start(ctx)
		deps.OnShutdown(scheduler.Shutdown)
		deps.Logger.InfoContext(ctx, "scheduler ready", "concurrency", cfg.Concurrency, "poll_interval", cfg.PollInterval.String())
		return http.NotFoundHandler(), nil
	}
}
