// Command api is concord-api: it serves the public REST API, console BFF and edge endpoints (docs/API.md). It is an adapter over the Mail Core.
//
// main wires the shared bootstrap (internal/platform/service): base
// configuration, logging, telemetry, /livez /readyz /metrics on the admin
// address, and the graceful shutdown contract. The REST handler lives in
// internal/httpapi and talks to the core at CONCORD_CORE_URL.
package main

import (
	"context"
	"net/http"
	"net/url"
	"os"

	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
)

const serviceName = "concord-api"

// apiConfig is the base configuration plus the core address.
type apiConfig struct {
	config.Base
	// CoreURL is the Mail Core base URL, for example http://core:8080.
	CoreURL string `env:"CORE_URL,required"`
}

// Validate checks the API-specific variables; Base is validated separately.
func (c *apiConfig) Validate() error {
	if u, err := url.Parse(c.CoreURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return config.Invalid("CORE_URL", "must be an absolute http(s) URL")
	}
	return nil
}

func main() { os.Exit(run(context.Background(), nil)) }

// run loads the configuration (environ replaces the process environment when
// non-nil) and runs the service.
func run(ctx context.Context, environ map[string]string) int {
	prog := service.Program{Name: serviceName}
	var cfg apiConfig
	opts := []config.Option{config.WithDefaults(map[string]string{"SERVICE_NAME": serviceName})}
	if environ != nil {
		opts = append(opts, config.WithEnvironment(environ))
	}
	if err := config.Load(&cfg, opts...); err != nil {
		return service.ReportConfigError(prog, err)
	}
	return service.RunProgram(ctx, prog, cfg.Base, setup(cfg))
}

// setup builds the public handler. The orchestrator mounts the tools handler
// by adding Extra: {httpapi.ToolsPrefix: tools.Handler(...)} here.
func setup(cfg apiConfig) service.Setup {
	return func(_ context.Context, d service.Deps) (http.Handler, error) {
		api, err := httpapi.New(httpapi.Options{CoreURL: cfg.CoreURL, Logger: d.Logger})
		if err != nil {
			return nil, err
		}
		return api, nil
	}
}
