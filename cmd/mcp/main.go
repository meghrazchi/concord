// Command mcp is concord-mcp: it serves MCP (Streamable HTTP) and the tool-calling REST endpoints (docs/MCP_AND_TOOLS.md).
//
// main only wires the shared bootstrap (internal/platform/service): base
// configuration, logging, telemetry, /livez /readyz /metrics on the admin
// address, and the graceful shutdown contract. Adapter logic lives in
// internal/tools, internal/tools/mcpserver and internal/tools/toolsrest.
package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/server"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/mcpserver"
	"github.com/meghrazchi/concord/internal/tools/toolsrest"
)

// Config is the concord-mcp configuration.
type Config struct {
	config.Base
	// CoreURL is the Mail Core base URL (CONCORD_CORE_URL).
	CoreURL string `env:"CORE_URL,required"`
	// PublicURL is the externally visible base URL (CONCORD_MCP_PUBLIC_URL).
	PublicURL string `env:"MCP_PUBLIC_URL,required"`
	// AllowedOrigins are the browser origins allowed on /mcp
	// (CONCORD_MCP_ALLOWED_ORIGINS, comma-separated).
	AllowedOrigins []string `env:"MCP_ALLOWED_ORIGINS" envSeparator:","`
}

// Validate checks the service-specific variables.
func (c *Config) Validate() error {
	var errs []error
	if u, err := url.Parse(c.CoreURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, config.Invalid("CORE_URL", "must be an http(s) URL"))
	}
	if u, err := url.Parse(c.PublicURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, config.Invalid("MCP_PUBLIC_URL", "must be an http(s) URL"))
	} else if strings.TrimSuffix(u.Path, "/") != "" {
		errs = append(errs, config.Invalid("MCP_PUBLIC_URL", "must not have a path (serve MCP at the root of its host)"))
	} else if c.Env == config.EnvProd && u.Scheme != "https" {
		errs = append(errs, config.Invalid("MCP_PUBLIC_URL", "must be https in prod"))
	}
	return errors.Join(errs...)
}

func main() {
	p := service.Program{Name: "concord-mcp"}
	var cfg Config
	if err := config.Load(&cfg, config.WithDefaults(map[string]string{"SERVICE_NAME": p.Name})); err != nil {
		os.Exit(service.ReportConfigError(p, err))
	}
	// MCP responses are SSE streams that stay open while a tool runs or an
	// elicitation waits for the user, so the write timeout is longer than
	// the API default; clients reconnect the standalone stream after it.
	srvCfg := server.DefaultConfig()
	srvCfg.WriteTimeout = 5 * time.Minute
	err := service.Run(context.Background(), service.Options{Config: cfg.Base, ServerConfig: srvCfg, Setup: setup(cfg)})
	if err != nil {
		os.Exit(service.ExitRuntime)
	}
}

func setup(cfg Config) service.Setup {
	return func(_ context.Context, d service.Deps) (http.Handler, error) {
		httpClient := &http.Client{Timeout: 30 * time.Second}
		core := tools.NewCore(httpClient, cfg.CoreURL)
		reg, err := tools.NewDefaultRegistry(core)
		if err != nil {
			return nil, err
		}
		resolver := tools.NewAuthenticator(core.Credentials, clock.Real{})
		inv := tools.NewInvoker(reg, core.Audit, tools.InvokerOptions{
			Logger: d.Logger, MeterProvider: d.Telemetry.MeterProvider(),
		})
		origins := make([]string, 0, len(cfg.AllowedOrigins))
		for _, o := range cfg.AllowedOrigins {
			if o = strings.TrimSpace(o); o != "" {
				origins = append(origins, o)
			}
		}
		mcpSrv, err := mcpserver.New(mcpserver.Config{
			PublicURL:      cfg.PublicURL,
			AllowedOrigins: origins,
			AllowedKinds:   []authn.Kind{authn.KindMCP, authn.KindLive},
		}, inv, resolver, d.Logger)
		if err != nil {
			return nil, err
		}
		mux := http.NewServeMux()
		mcpSrv.Mount(mux)
		rest := toolsrest.NewHandler(inv, resolver, toolsrest.Config{
			AllowedKinds: []authn.Kind{authn.KindMCP, authn.KindLive, authn.KindTest},
		}, d.Logger)
		mux.Handle("/v1/tools", rest)
		mux.Handle("/v1/tools/", rest)
		return mux, nil
	}
}
