// Command worker is concord-worker: it runs the transactional, marketing and ops queue consumers.
//
// main only wires the shared bootstrap (internal/platform/service): base
// configuration, logging, telemetry, /livez /readyz /metrics on the admin
// address, and the graceful shutdown contract. Adapter logic lives in
// internal/... packages. Today the public listener serves the KumoMTA
// log-hook endpoint (internal/ops/kumoevents) when CONCORD_KUMO_HOOK_SECRET
// is set.
package main

import (
	"context"
	"net/http"
	"os"
	"time"

	"github.com/meghrazchi/concord/internal/ops/kumoevents"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
)

const serviceName = "concord-worker"

// workerConfig is the base configuration plus the adapters' variables.
type workerConfig struct {
	config.Base
	kumoevents.Config
}

// coreTimeout bounds every call to the Mail Core.
const coreTimeout = 30 * time.Second

func main() { os.Exit(run(context.Background(), nil)) }

// run loads the configuration (environ replaces the process environment when
// non-nil) and runs the service.
func run(ctx context.Context, environ map[string]string) int {
	prog := service.Program{Name: serviceName}
	var cfg workerConfig
	opts := []config.Option{config.WithDefaults(map[string]string{"SERVICE_NAME": serviceName})}
	if environ != nil {
		opts = append(opts, config.WithEnvironment(environ))
	}
	if err := config.Load(&cfg, opts...); err != nil {
		return service.ReportConfigError(prog, err)
	}
	return service.RunProgram(ctx, prog, cfg.Base, setup(cfg))
}

func setup(cfg workerConfig) service.Setup {
	return func(_ context.Context, d service.Deps) (http.Handler, error) {
		return kumoevents.Setup(cfg.Config, &http.Client{Timeout: coreTimeout}, d.Logger)
	}
}
