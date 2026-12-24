// Command api is concord-api: it serves the public REST API, console BFF and edge endpoints (docs/API.md). It is an adapter over the Mail Core.
//
// "concord-api --role=admin" runs the staff console backend (ADR-026) on its
// own origin; see admin.go.
//
// "concord-api --role=edge" runs the edge role instead: the public,
// unauthenticated endpoints (RFC 8058 one-click unsubscribe, MTA-STS
// policies) on their own deployment, isolated from the authenticated API
// (see edge.go).
//
// main wires the shared bootstrap (internal/platform/service): base
// configuration, logging, telemetry, /livez /readyz /metrics on the admin
// address, and the graceful shutdown contract. The REST handler lives in
// internal/httpapi and talks to the core at CONCORD_CORE_URL.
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

	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clientip"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/platform/workload"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/toolsrest"
)

const serviceName = "concord-api"

// apiConfig is the base configuration plus the core address.
type apiConfig struct {
	config.Base
	// CoreURL is the Mail Core base URL, for example http://core:8080.
	CoreURL string `env:"CORE_URL,required"`
	// ConsoleToken is the service token the console adapter presents to the
	// core's IdentityService (CONCORD_CONSOLE_TOKEN, at least 32 bytes).
	// Empty disables the /console/v1 endpoints. Never logged.
	ConsoleToken string `env:"CONSOLE_TOKEN"`
	// ConsoleOrigin is the only origin allowed to make unsafe console
	// requests (CONCORD_CONSOLE_ORIGIN); https required in production.
	ConsoleOrigin string `env:"CONSOLE_ORIGIN"`
	// OAuthEnabled serves the OAuth 2.1 authorization server of the MCP
	// server on the console origin (CONCORD_OAUTH_ENABLED; requires the
	// console, and the core's CONCORD_OAUTH_RESOURCES).
	OAuthEnabled bool `env:"OAUTH_ENABLED"`
	// TrustedProxies lists the addresses or CIDR prefixes of the proxies in
	// front of the API (CONCORD_TRUSTED_PROXIES, comma-separated): only
	// their X-Forwarded-For is believed. Required when CONCORD_ENV=prod,
	// where the API always sits behind the ingress and the peer address
	// would otherwise be the same for every client.
	TrustedProxies string `env:"TRUSTED_PROXIES"`
	// WebmailStalwartURL is Stalwart's JMAP base URL; setting it serves the
	// webmail JMAP proxy under /jmap (CONCORD_WEBMAIL_STALWART_URL). The
	// other CONCORD_WEBMAIL_* variables are then required.
	WebmailStalwartURL string `env:"WEBMAIL_STALWART_URL"`
	// WebmailMasterUser is the Stalwart master user the proxy acts as a
	// mailbox through (CONCORD_WEBMAIL_MASTER_USER).
	WebmailMasterUser string `env:"WEBMAIL_MASTER_USER"`
	// WebmailMasterSecret is its secret (CONCORD_WEBMAIL_MASTER_SECRET,
	// at least 16 bytes). Never logged.
	WebmailMasterSecret string `env:"WEBMAIL_MASTER_SECRET"`
	// WebmailPublicURL is the origin webmail clients reach this API at
	// (CONCORD_WEBMAIL_PUBLIC_URL); the JMAP session's URLs are built from it.
	WebmailPublicURL string `env:"WEBMAIL_PUBLIC_URL"`
}

// Validate checks the API-specific variables; Base is validated separately.
func (c *apiConfig) Validate() error {
	if u, err := url.Parse(c.CoreURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return config.Invalid("CORE_URL", "must be an absolute http(s) URL")
	}
	if err := c.validateProxies(); err != nil {
		return err
	}
	if err := c.validateWebmail(); err != nil {
		return err
	}
	if c.ConsoleToken == "" {
		if c.OAuthEnabled {
			return config.Invalid("OAUTH_ENABLED", "requires CONCORD_CONSOLE_TOKEN (consent runs in a console session)")
		}
		return nil
	}
	return c.validateConsole()
}

// validateConsole checks the console variables once CONCORD_CONSOLE_TOKEN
// is set.
func (c *apiConfig) validateConsole() error {
	if len(c.ConsoleToken) < 32 {
		return config.Invalid("CONSOLE_TOKEN", "must be at least 32 bytes")
	}
	u, err := url.Parse(c.ConsoleOrigin)
	if err != nil || u.Host == "" || u.Path != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return config.Invalid("CONSOLE_ORIGIN", "must be an origin such as https://console.example.com when CONCORD_CONSOLE_TOKEN is set")
	}
	if c.Env == config.EnvProd && u.Scheme != "https" {
		return config.Invalid("CONSOLE_ORIGIN", "must use https when CONCORD_ENV=prod (the session cookie is Secure)")
	}
	return nil
}

// validateWebmail checks the webmail variables: all unset (the proxy is
// off) or all set and well formed.
func (c *apiConfig) validateWebmail() error {
	if c.WebmailStalwartURL == "" {
		for name, value := range map[string]string{
			"WEBMAIL_MASTER_USER": c.WebmailMasterUser, "WEBMAIL_MASTER_SECRET": c.WebmailMasterSecret, "WEBMAIL_PUBLIC_URL": c.WebmailPublicURL,
		} {
			if value != "" {
				return config.Invalid(name, "requires CONCORD_WEBMAIL_STALWART_URL")
			}
		}
		return nil
	}
	if u, err := url.Parse(c.WebmailStalwartURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return config.Invalid("WEBMAIL_STALWART_URL", "must be an http(s) URL without credentials")
	}
	if c.WebmailMasterUser == "" || strings.ContainsAny(c.WebmailMasterUser, "%@:") {
		return config.Invalid("WEBMAIL_MASTER_USER", "is required and must not contain '%', '@' or ':'")
	}
	if len(c.WebmailMasterSecret) < 16 {
		return config.Invalid("WEBMAIL_MASTER_SECRET", "must be at least 16 bytes")
	}
	return c.validateWebmailPublicURL()
}

// validateWebmailPublicURL checks CONCORD_WEBMAIL_PUBLIC_URL: an origin, and
// https in production because app passwords travel in Basic authentication.
func (c *apiConfig) validateWebmailPublicURL() error {
	u, err := url.Parse(c.WebmailPublicURL)
	if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return config.Invalid("WEBMAIL_PUBLIC_URL", "must be an origin such as https://api.example.com")
	}
	if c.Env == config.EnvProd && u.Scheme != "https" {
		return config.Invalid("WEBMAIL_PUBLIC_URL", "must use https when CONCORD_ENV=prod (app passwords travel in Basic authentication)")
	}
	return nil
}

// webmailOptions is the JMAP proxy configuration; nil when it is off.
func (c *apiConfig) webmailOptions(deps service.Deps) *httpapi.WebmailOptions {
	if c.WebmailStalwartURL == "" {
		return nil
	}
	opts := &httpapi.WebmailOptions{
		StalwartURL: c.WebmailStalwartURL, MasterUser: c.WebmailMasterUser, MasterSecret: c.WebmailMasterSecret,
		PublicURL: c.WebmailPublicURL,
	}
	if deps.Telemetry != nil {
		opts.Meter = deps.Telemetry.MeterProvider().Meter(serviceName)
	}
	return opts
}

// validateProxies checks CONCORD_TRUSTED_PROXIES: well formed, and set in
// production.
func (c *apiConfig) validateProxies() error {
	proxies, err := httpapi.ParseTrustedProxies(c.TrustedProxies)
	switch {
	case err != nil:
		return config.Invalid("TRUSTED_PROXIES", "must be a comma-separated list of IP addresses or CIDR prefixes")
	case c.Env == config.EnvProd && len(proxies) == 0:
		return config.Invalid("TRUSTED_PROXIES", "is required when CONCORD_ENV=prod (the ingress's addresses), or every client shares one rate limit")
	}
	return nil
}

func main() { os.Exit(run(context.Background(), os.Args[1:], nil)) }

// Roles of the binary (--role).
const (
	roleAPI   = "api"
	roleEdge  = "edge"
	roleAdmin = "admin"
)

// errUsage reports invalid command-line arguments.
var errUsage = errors.New("usage: concord-api [--role=api|edge|admin]")

// parseRole reads --role from args (default api).
func parseRole(args []string) (string, error) {
	fs := flag.NewFlagSet(serviceName, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	role := fs.String("role", roleAPI, "api (REST API and console), edge (public unsubscribe and MTA-STS endpoints) or admin (staff console backend)")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || (*role != roleAPI && *role != roleEdge && *role != roleAdmin) {
		return "", errUsage
	}
	return *role, nil
}

// run parses the role, loads its configuration (environ replaces the
// process environment when non-nil) and runs the service.
func run(ctx context.Context, args []string, environ map[string]string) int {
	role, err := parseRole(args)
	if err != nil {
		return service.ReportConfigError(service.Program{Name: serviceName}, err)
	}
	switch role {
	case roleEdge:
		return runEdge(ctx, environ)
	case roleAdmin:
		return runAdmin(ctx, environ)
	}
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

// coreTimeout bounds every call to the Mail Core.
const coreTimeout = 30 * time.Second

// setup builds the public handler: the REST API, with the tool-calling
// endpoints (internal/tools/toolsrest) mounted at /v1/tools.
func setup(cfg apiConfig) service.Setup {
	return func(_ context.Context, deps service.Deps) (http.Handler, error) {
		proxies, err := httpapi.ParseTrustedProxies(cfg.TrustedProxies)
		if err != nil {
			return nil, config.Invalid("TRUSTED_PROXIES", "must be a comma-separated list of IP addresses or CIDR prefixes")
		}
		core := tools.NewCore(clientip.Forward(workload.Wrap(&http.Client{Timeout: coreTimeout}, cfg.WorkloadTokenFile)), cfg.CoreURL)
		reg, err := tools.NewDefaultRegistry(core)
		if err != nil {
			return nil, err
		}
		invOpts := tools.InvokerOptions{Logger: deps.Logger}
		if deps.Telemetry != nil {
			invOpts.MeterProvider = deps.Telemetry.MeterProvider()
		}
		inv := tools.NewInvoker(reg, core.Audit, invOpts)
		toolsHandler := toolsrest.NewHandler(inv, tools.NewAuthenticator(core.Credentials, clock.Real{}), toolsrest.Config{
			AllowedKinds: []authn.Kind{authn.KindMCP, authn.KindLive, authn.KindTest},
		}, deps.Logger)
		api, err := httpapi.New(httpapi.Options{
			CoreURL: cfg.CoreURL, Logger: deps.Logger,
			HTTPClient:   workload.Wrap(&http.Client{Timeout: coreTimeout}, cfg.WorkloadTokenFile),
			Extra:        map[string]http.Handler{httpapi.ToolsPrefix: toolsHandler},
			ConsoleToken: cfg.ConsoleToken, ConsoleOrigin: cfg.ConsoleOrigin, OAuth: cfg.OAuthEnabled,
			TrustedProxies: proxies, Webmail: cfg.webmailOptions(deps),
		})
		if err != nil {
			return nil, err
		}
		return api, nil
	}
}
