// Command worker is concord-worker: it consumes the transactional and
// marketing delivery queues (NATS JetStream) and asks the Mail Core to
// deliver each entry (internal/worker, ADR-004, ADR-013).
//
// main only loads the configuration and wires internal/worker into the
// shared bootstrap (internal/platform/service): logging, telemetry, /livez
// /readyz /metrics on the admin address, and the graceful shutdown
// contract, under which in-flight deliveries are drained before the
// process exits. The public listener serves the KumoMTA log-hook endpoint
// (internal/ops/kumoevents) when CONCORD_KUMO_HOOK_SECRET is set. Both
// call the core with the same CONCORD_CORE_URL and CONCORD_WORKER_TOKEN.
// "concord-worker dlq-replay" publishes dead-lettered entries back to
// their lane (docs/OPERATIONS.md).
package main

import (
	"context"
	"net/http"
	"os"

	"github.com/meghrazchi/concord/internal/ops/kumoevents"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/platform/workload"
	"github.com/meghrazchi/concord/internal/worker"
)

// workerConfig is the worker configuration plus the KumoMTA log hook's
// variables. The hook reaches the core through the worker's CoreURL and
// WorkerToken (one source for each variable).
type workerConfig struct {
	// Worker configures the queue consumers and the core client
	// (CONCORD_CORE_URL, CONCORD_WORKER_TOKEN, CONCORD_NATS_*, ...).
	Worker worker.Config
	// Kumo configures the log-hook endpoint (CONCORD_KUMO_HOOK_SECRET*).
	Kumo kumoevents.Config
}

// kumo returns the log hook's configuration with the worker's core
// settings.
func (c *workerConfig) kumo() kumoevents.Config {
	k := c.Kumo
	k.CoreURL, k.WorkerToken = c.Worker.CoreURL, c.Worker.WorkerToken
	return k
}

func main() {
	os.Exit(run(context.Background(), os.Args[1:], nil))
}

// run loads the configuration (environ replaces the process environment
// when non-nil) and runs a subcommand when args names one, otherwise the
// service.
func run(ctx context.Context, args []string, environ map[string]string) int {
	program := service.Program{Name: worker.ServiceName}
	var cfg workerConfig
	opts := []config.Option{config.WithDefaults(map[string]string{"SERVICE_NAME": program.Name})}
	if environ != nil {
		opts = append(opts, config.WithEnvironment(environ))
	}
	if err := config.Load(&cfg, opts...); err != nil {
		return service.ReportConfigError(program, err)
	}
	if len(args) > 0 {
		return worker.RunCommand(ctx, &cfg.Worker, args, os.Stdout, os.Stderr)
	}
	return service.RunProgram(ctx, program, cfg.Worker.Base, setup(cfg))
}

// setup builds the log-hook handler first (it has no side effects), then
// starts the queue consumers; the public listener serves the hook (404
// everywhere when it is off).
func setup(cfg workerConfig) service.Setup {
	return func(ctx context.Context, d service.Deps) (http.Handler, error) {
		hook, err := kumoevents.Setup(cfg.kumo(), workload.Wrap(worker.NewCoreHTTPClient(cfg.Worker.CoreURL), cfg.Worker.WorkloadTokenFile), d.Logger)
		if err != nil {
			return nil, err
		}
		if _, err := worker.Setup(cfg.Worker)(ctx, d); err != nil {
			return nil, err
		}
		return hook, nil
	}
}
