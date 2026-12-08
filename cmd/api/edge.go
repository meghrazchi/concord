package main

import (
	"context"
	"net/http"
	"net/url"

	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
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
	return nil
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
	return func(_ context.Context, d service.Deps) (http.Handler, error) {
		proxies, err := httpapi.ParseTrustedProxies(cfg.TrustedProxies)
		if err != nil {
			return nil, config.Invalid("TRUSTED_PROXIES", "must be a comma-separated list of IP addresses or CIDR prefixes")
		}
		host, err := cfg.unsubscribeHost()
		if err != nil {
			return nil, err
		}
		edge, err := httpapi.NewEdge(httpapi.EdgeOptions{
			CoreURL: cfg.CoreURL, Token: cfg.EdgeToken, UnsubscribeHost: host,
			HTTPClient: &http.Client{Timeout: httpapi.DefaultEdgeCoreTimeout}, Logger: d.Logger, TrustedProxies: proxies,
		})
		if err != nil {
			return nil, err
		}
		return edge, nil
	}
}
