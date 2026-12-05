// Command worker is concord-worker: it consumes the transactional and
// marketing delivery queues (NATS JetStream) and asks the Mail Core to
// deliver each entry (internal/worker, ADR-004, ADR-013).
//
// main only loads the configuration and wires internal/worker into the
// shared bootstrap (internal/platform/service): logging, telemetry, /livez
// /readyz /metrics on the admin address, and the graceful shutdown
// contract, under which in-flight deliveries are drained before the
// process exits.
package main

import (
	"context"
	"os"

	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/worker"
)

func main() {
	os.Exit(run(context.Background()))
}

func run(ctx context.Context) int {
	p := service.Program{Name: worker.ServiceName}
	var cfg worker.Config
	if err := config.Load(&cfg, config.WithDefaults(map[string]string{"SERVICE_NAME": p.Name})); err != nil {
		return service.ReportConfigError(p, err)
	}
	return service.RunProgram(ctx, p, cfg.Base, worker.Setup(cfg))
}
