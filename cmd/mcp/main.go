// Command mcp is concord-mcp: it serves MCP (Streamable HTTP) and the tool-calling REST endpoints (docs/MCP_AND_TOOLS.md).
//
// "concord-mcp --role=admin" runs the staff MCP server instead (ADR-026
// addendum): see admin.go.
//
// main only wires the shared bootstrap (internal/platform/service): base
// configuration, logging, telemetry, /livez /readyz /metrics on the admin
// address, and the graceful shutdown contract. Adapter logic lives in
// internal/tools, internal/tools/mcpserver and internal/tools/toolsrest.
package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clientip"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/server"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/platform/workload"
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
	// AuthorizationServer is the issuer of the OAuth 2.1 authorization
	// server (CONCORD_MCP_AUTHORIZATION_SERVER, the console origin of
	// concord-api, for example https://console.concord.example). Set, /mcp
	// accepts OAuth access tokens issued for this resource and the RFC
	// 9728 metadata names the server; empty, keys only.
	AuthorizationServer string `env:"MCP_AUTHORIZATION_SERVER"`
	// TrustedProxies are the proxies in front of concord-mcp
	// (CONCORD_TRUSTED_PROXIES), whose X-Forwarded-For names the client an
	// organization's IP allowlist is checked against.
	TrustedProxies string `env:"TRUSTED_PROXIES"`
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
	errs = append(errs, c.validateAuthorizationServer())
	if _, err := clientip.ParsePrefixes(c.TrustedProxies); err != nil {
		errs = append(errs, config.Invalid("TRUSTED_PROXIES", "must be a comma-separated list of IP addresses or CIDR prefixes"))
	}
	return errors.Join(errs...)
}

// validateAuthorizationServer checks CONCORD_MCP_AUTHORIZATION_SERVER:
// empty, or an http(s) origin (https in prod).
func (c *Config) validateAuthorizationServer() error {
	if c.AuthorizationServer == "" {
		return nil
	}
	u, err := url.Parse(c.AuthorizationServer)
	switch {
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || strings.TrimSuffix(u.Path, "/") != "":
		return config.Invalid("MCP_AUTHORIZATION_SERVER", "must be an http(s) origin without a path")
	case c.Env == config.EnvProd && u.Scheme != "https":
		return config.Invalid("MCP_AUTHORIZATION_SERVER", "must be https in prod")
	}
	return nil
}

// Roles of the binary (--role).
const (
	roleCustomer = "customer"
	roleAdmin    = "admin"
)

// errUsage reports invalid command-line arguments.
var errUsage = errors.New("usage: concord-mcp [--role=customer|admin]")

// parseRole reads --role from args (default customer).
func parseRole(args []string) (string, error) {
	fs := flag.NewFlagSet("concord-mcp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	role := fs.String("role", roleCustomer, "customer (the MCP server of organizations) or admin (the staff MCP server)")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || (*role != roleCustomer && *role != roleAdmin) {
		return "", errUsage
	}
	return *role, nil
}

func main() { os.Exit(run(context.Background(), os.Args[1:], nil)) }

// run parses the role, loads its configuration (environ replaces the process
// environment when non-nil) and runs the server.
func run(ctx context.Context, args []string, environ map[string]string) int {
	role, err := parseRole(args)
	if err != nil {
		return service.ReportConfigError(service.Program{Name: "concord-mcp"}, err)
	}
	if role == roleAdmin {
		return runAdmin(ctx, service.Program{}, environ)
	}
	p := service.Program{Name: "concord-mcp"}
	var cfg Config
	opts := []config.Option{config.WithDefaults(map[string]string{"SERVICE_NAME": p.Name})}
	if environ != nil {
		opts = append(opts, config.WithEnvironment(environ))
	}
	if err := config.Load(&cfg, opts...); err != nil {
		return service.ReportConfigError(p, err)
	}
	// MCP responses are SSE streams that stay open while a tool runs or an
	// elicitation waits for the user, so the write timeout is longer than
	// the API default; clients reconnect the standalone stream after it.
	srvCfg := server.DefaultConfig()
	srvCfg.WriteTimeout = 5 * time.Minute
	if err := service.Run(ctx, service.Options{Config: cfg.Base, ServerConfig: srvCfg, Setup: setup(cfg)}); err != nil {
		return service.ExitRuntime
	}
	return service.ExitOK
}

func setup(cfg Config) service.Setup {
	return func(_ context.Context, deps service.Deps) (http.Handler, error) {
		httpClient := clientip.Forward(workload.Wrap(&http.Client{Timeout: 30 * time.Second}, cfg.WorkloadTokenFile))
		proxies, err := clientip.ParsePrefixes(cfg.TrustedProxies)
		if err != nil {
			return nil, config.Invalid("TRUSTED_PROXIES", "must be a comma-separated list of IP addresses or CIDR prefixes")
		}
		core := tools.NewCore(httpClient, cfg.CoreURL)
		reg, err := tools.NewDefaultRegistry(core)
		if err != nil {
			return nil, err
		}
		// Tool-calling REST accepts keys only; /mcp also accepts OAuth
		// access tokens issued for its resource when OAuth is configured.
		resolver := tools.NewAuthenticator(core.Credentials, clock.Real{})
		mcpResolver := resolver
		var authServers []string
		if cfg.AuthorizationServer != "" {
			resource, err := mcpserver.ResourceURL(cfg.PublicURL)
			if err != nil {
				return nil, err
			}
			mcpResolver = tools.NewResourceAuthenticator(core.Credentials, clock.Real{}, resource)
			authServers = []string{strings.TrimSuffix(cfg.AuthorizationServer, "/")}
		}
		inv := tools.NewInvoker(reg, core.Audit, tools.InvokerOptions{
			Logger: deps.Logger, MeterProvider: deps.Telemetry.MeterProvider(),
		})
		origins := make([]string, 0, len(cfg.AllowedOrigins))
		for _, o := range cfg.AllowedOrigins {
			if o = strings.TrimSpace(o); o != "" {
				origins = append(origins, o)
			}
		}
		mcpSrv, err := mcpserver.New(mcpserver.Config{
			PublicURL:            cfg.PublicURL,
			AllowedOrigins:       origins,
			AllowedKinds:         []authn.Kind{authn.KindMCP, authn.KindLive},
			AuthorizationServers: authServers,
		}, inv, mcpResolver, deps.Logger)
		if err != nil {
			return nil, err
		}
		mux := http.NewServeMux()
		mcpSrv.Mount(mux)
		rest := toolsrest.NewHandler(inv, resolver, toolsrest.Config{
			AllowedKinds: []authn.Kind{authn.KindMCP, authn.KindLive, authn.KindTest},
		}, deps.Logger)
		mux.Handle("/v1/tools", rest)
		mux.Handle("/v1/tools/", rest)
		return clientip.Middleware(proxies, mux), nil
	}
}
