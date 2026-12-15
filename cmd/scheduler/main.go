// Command scheduler is concord-scheduler: it claims due schedules from the
// Mail Core under a fencing epoch and asks the core to run them
// (internal/scheduler, ARCHITECTURE.md section 4.5).
//
// main only loads the configuration and wires internal/scheduler into the
// shared bootstrap (internal/platform/service): logging, telemetry, /livez
// /readyz /metrics on the admin address, and the graceful shutdown
// contract, under which the poll loop stops and the runs in flight are
// drained before the process exits. The scheduler holds no database
// credentials and sends nothing itself.
package main

import (
	"context"
	"os"

	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/scheduler"
)

func main() {
	os.Exit(run(context.Background(), nil))
}

// run loads the configuration (environ replaces the process environment
// when non-nil) and runs the service.
func run(ctx context.Context, environ map[string]string) int {
	program := service.Program{Name: scheduler.ServiceName}
	var cfg scheduler.Config
	opts := []config.Option{config.WithDefaults(map[string]string{"SERVICE_NAME": program.Name})}
	if environ != nil {
		opts = append(opts, config.WithEnvironment(environ))
	}
	if err := config.Load(&cfg, opts...); err != nil {
		return service.ReportConfigError(program, err)
	}
	return service.RunProgram(ctx, program, cfg.Base, scheduler.Setup(cfg))
}
