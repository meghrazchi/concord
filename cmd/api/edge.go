package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
	pvalkey "github.com/meghrazchi/concord/internal/platform/ratelimit/valkey"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/platform/workload"
)

// edgeServiceName is the default CONCORD_SERVICE_NAME of the edge role.
const edgeServiceName = "concord-edge"

// edgeConfig is the configuration of the edge role.
type edgeConfig struct {
	config.Base
	// CoreURL is the Mail Core base URL, for example http://core:8080.
	CoreURL string `env:"CORE_URL,required"`
	// EdgeToken is the service token the edge presents to the core's
	// EdgeService (CONCORD_EDGE_TOKEN, at least 32 bytes; the same value as
	// the core's). Never logged.
	EdgeToken string `env:"EDGE_TOKEN,required"`
	// UnsubscribeBaseURL is the public base URL of the unsubscribe host
	// (CONCORD_UNSUBSCRIBE_BASE_URL, the same value as the core's, which
	// writes it into List-Unsubscribe). Its host serves /u/{token}; empty
	// serves MTA-STS only.
	UnsubscribeBaseURL string `env:"UNSUBSCRIBE_BASE_URL"`
	// TrustedProxies lists the proxies in front of the edge
	// (CONCORD_TRUSTED_PROXIES), whose X-Forwarded-For is believed for the
	// per-address rate limit. Required when CONCORD_ENV=prod.
	TrustedProxies string `env:"TRUSTED_PROXIES"`

	// ValkeyURL is the server of the shared per-address rate limit
	// (CONCORD_VALKEY_URL, the same rules as the core's): every edge
	// replica counts on it, so a client gets one limit, not one per
	// replica. Required when CONCORD_ENV=prod; empty limits per replica.
	// Never logged.
	ValkeyURL string `env:"VALKEY_URL"`
	// ValkeyPoolSize is the number of pipelined connections per replica
	// (CONCORD_VALKEY_POOL_SIZE).
	ValkeyPoolSize int `env:"VALKEY_POOL_SIZE" envDefault:"4"`
	// ValkeyTimeout bounds one check; past it the replica's own limiter
	// decides (CONCORD_VALKEY_TIMEOUT).
	ValkeyTimeout time.Duration `env:"VALKEY_TIMEOUT" envDefault:"100ms"`
	// ValkeyDialTimeout bounds connecting (CONCORD_VALKEY_DIAL_TIMEOUT).
	ValkeyDialTimeout time.Duration `env:"VALKEY_DIAL_TIMEOUT" envDefault:"2s"`
}

// valkeyConfig is the configuration of the shared limiter.
func (c *edgeConfig) valkeyConfig() pvalkey.Config {
	return pvalkey.Config{
		URL: c.ValkeyURL, PoolSize: c.ValkeyPoolSize, Timeout: c.ValkeyTimeout, DialTimeout: c.ValkeyDialTimeout,
	}
}

// validateValkey checks the CONCORD_VALKEY_* variables. Messages never
// include the URL (it may hold a password).
func (c *edgeConfig) validateValkey() error {
	prod := c.Env == config.EnvProd
	if strings.TrimSpace(c.ValkeyURL) == "" {
		if prod {
			return config.Invalid("VALKEY_URL", "is required when CONCORD_ENV=prod (the shared per-address rate limit)")
		}
		return nil
	}
	sec, err := pvalkey.ParseURL(c.ValkeyURL)
	if err != nil {
		return config.Invalid("VALKEY_URL", "must be a valkey://, valkeys://, redis:// or rediss:// URL naming one server")
	}
	if prod {
		if issues := sec.ProdIssues(); len(issues) > 0 {
			return config.Invalid("VALKEY_URL", issues[0])
		}
	}
	if c.ValkeyPoolSize < 1 || c.ValkeyPoolSize > pvalkey.MaxPoolSize {
		return config.Invalid("VALKEY_POOL_SIZE", fmt.Sprintf("must be between 1 and %d", pvalkey.MaxPoolSize))
	}
	if c.ValkeyTimeout <= 0 || c.ValkeyDialTimeout <= 0 {
		return config.Invalid("VALKEY_TIMEOUT", "CONCORD_VALKEY_TIMEOUT and CONCORD_VALKEY_DIAL_TIMEOUT must be positive")
	}
	return nil
}

// unsubscribeHost returns the host of UnsubscribeBaseURL ("" when unset).
func (c *edgeConfig) unsubscribeHost() (string, error) {
	if c.UnsubscribeBaseURL == "" {
		return "", nil
	}
	u, err := url.Parse(c.UnsubscribeBaseURL)
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "https" && u.Scheme != "http") {
		return "", config.Invalid("UNSUBSCRIBE_BASE_URL", "must be an absolute URL such as https://unsub.example.com, without a path")
	}
	if c.Env == config.EnvProd && u.Scheme != "https" {
		return "", config.Invalid("UNSUBSCRIBE_BASE_URL", "must use https when CONCORD_ENV=prod")
	}
	return u.Hostname(), nil
}

// Validate checks the edge variables; Base is validated separately.
func (c *edgeConfig) Validate() error {
	if u, err := url.Parse(c.CoreURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return config.Invalid("CORE_URL", "must be an absolute http(s) URL")
	}
	if len(c.EdgeToken) < 32 {
		return config.Invalid("EDGE_TOKEN", "must be at least 32 bytes")
	}
	if _, err := c.unsubscribeHost(); err != nil {
		return err
	}
	proxies, err := httpapi.ParseTrustedProxies(c.TrustedProxies)
	switch {
	case err != nil:
		return config.Invalid("TRUSTED_PROXIES", "must be a comma-separated list of IP addresses or CIDR prefixes")
	case c.Env == config.EnvProd && len(proxies) == 0:
		return config.Invalid("TRUSTED_PROXIES", "is required when CONCORD_ENV=prod (the ingress's addresses), or every client shares one rate limit")
	}
	return c.validateValkey()
}

// runEdge loads the edge configuration and runs the edge role.
func runEdge(ctx context.Context, environ map[string]string) int {
	prog := service.Program{Name: edgeServiceName}
	var cfg edgeConfig
	opts := []config.Option{config.WithDefaults(map[string]string{"SERVICE_NAME": edgeServiceName})}
	if environ != nil {
		opts = append(opts, config.WithEnvironment(environ))
	}
	if err := config.Load(&cfg, opts...); err != nil {
		return service.ReportConfigError(prog, err)
	}
	return service.RunProgram(ctx, prog, cfg.Base, setupEdge(cfg))
}

// setupEdge builds the edge handler.
func setupEdge(cfg edgeConfig) service.Setup {
	return func(_ context.Context, deps service.Deps) (http.Handler, error) {
		proxies, err := httpapi.ParseTrustedProxies(cfg.TrustedProxies)
		if err != nil {
			return nil, config.Invalid("TRUSTED_PROXIES", "must be a comma-separated list of IP addresses or CIDR prefixes")
		}
		host, err := cfg.unsubscribeHost()
		if err != nil {
			return nil, err
		}
		opts := httpapi.EdgeOptions{
			CoreURL: cfg.CoreURL, Token: cfg.EdgeToken, UnsubscribeHost: host,
			HTTPClient: workload.Wrap(&http.Client{Timeout: httpapi.DefaultEdgeCoreTimeout}, cfg.WorkloadTokenFile), Logger: deps.Logger, TrustedProxies: proxies,
		}
		if deps.Telemetry != nil {
			opts.Meter = deps.Telemetry.Meter(edgeServiceName)
		}
		if err := addSharedLimiter(cfg, deps, &opts); err != nil {
			return nil, err
		}
		edge, err := httpapi.NewEdge(opts)
		if err != nil {
			return nil, err
		}
		return edge, nil
	}
}

// addSharedLimiter sets the Valkey limiter of the per-address rate limit
// when CONCORD_VALKEY_URL is set. It connects lazily; its health is an
// advisory /readyz check, because the edge keeps serving (on the
// per-replica limiter) while Valkey is down.
func addSharedLimiter(cfg edgeConfig, deps service.Deps, opts *httpapi.EdgeOptions) error {
	if strings.TrimSpace(cfg.ValkeyURL) == "" {
		return nil
	}
	if err := cfg.validateValkey(); err != nil {
		return err
	}
	limiter, err := pvalkey.New(cfg.valkeyConfig(), clock.Real{})
	if err != nil {
		return config.Invalid("VALKEY_URL", "cannot configure the shared rate limiter")
	}
	if deps.Health != nil {
		if err := deps.Health.RegisterAdvisory("ratelimit", limiter.Ping); err != nil {
			limiter.Close()
			return fmt.Errorf("edge: %w", err)
		}
	}
	if deps.OnShutdown != nil {
		deps.OnShutdown(func(context.Context) error {
			limiter.Close()
			return nil
		})
	}
	opts.SharedLimiter = limiter
	return nil
}
