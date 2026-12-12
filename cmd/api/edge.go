package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/internal/edgecert"
	"github.com/meghrazchi/concord/internal/edgecert/acmeissuer"
	"github.com/meghrazchi/concord/internal/edgecert/corerpc"
	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
	pvalkey "github.com/meghrazchi/concord/internal/platform/ratelimit/valkey"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/platform/workload"
)

// edgeServiceName is the default CONCORD_SERVICE_NAME of the edge role.
const edgeServiceName = "concord-edge"

// tlsShutdownGrace is how long the customer TLS listener drains.
const tlsShutdownGrace = 20 * time.Second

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

	// TLSAddr is where the edge serves TLS for customer hosts
	// (CONCORD_TLS_ADDR, for example :8443): mta-sts., links., autoconfig.
	// and autodiscover.<domain> that CNAME to the platform. Empty turns
	// per-domain certificates off (the ingress terminates TLS for the hosts
	// listed in the chart). It needs the ACME variables below.
	TLSAddr string `env:"TLS_ADDR"`
	// TLSProxyProtocol makes the TLS listener require a PROXY protocol v2
	// header (CONCORD_TLS_PROXY_PROTOCOL): the ingress passes TLS through
	// and reports the client address in it.
	TLSProxyProtocol bool `env:"TLS_PROXY_PROTOCOL"`
	// ACMEDirectoryURL is the ACME directory
	// (CONCORD_ACME_DIRECTORY_URL, for example
	// https://acme-v02.api.letsencrypt.org/directory); https when
	// CONCORD_ENV=prod.
	ACMEDirectoryURL string `env:"ACME_DIRECTORY_URL"`
	// ACMEEmail is the optional account contact (CONCORD_ACME_EMAIL).
	ACMEEmail string `env:"ACME_EMAIL"`
	// ACMEAccountKey is the ECDSA ACME account key in PEM
	// (CONCORD_ACME_ACCOUNT_KEY), from OpenBao through ExternalSecrets.
	// Never logged, never in git.
	ACMEAccountKey string `env:"ACME_ACCOUNT_KEY"`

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
	if err := c.validateTLS(); err != nil {
		return err
	}
	return c.validateValkey()
}

// validateTLS checks the per-domain certificate variables: all of them or
// none. Messages never include the account key.
func (c *edgeConfig) validateTLS() error {
	if c.TLSAddr == "" {
		if c.ACMEDirectoryURL != "" || c.ACMEAccountKey != "" {
			return config.Invalid("TLS_ADDR", "is required with the CONCORD_ACME_* variables")
		}
		return nil
	}
	if _, _, err := net.SplitHostPort(c.TLSAddr); err != nil {
		return config.Invalid("TLS_ADDR", "must be a listen address such as :8443")
	}
	u, err := url.Parse(c.ACMEDirectoryURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return config.Invalid("ACME_DIRECTORY_URL", "must be the ACME directory URL")
	}
	if c.Env == config.EnvProd && u.Scheme != "https" {
		return config.Invalid("ACME_DIRECTORY_URL", "must use https when CONCORD_ENV=prod")
	}
	if _, err := acmeissuer.ParseAccountKey(c.ACMEAccountKey); err != nil {
		return config.Invalid("ACME_ACCOUNT_KEY", "must be an ECDSA private key in PEM (from OpenBao through ExternalSecrets)")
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
	return func(ctx context.Context, deps service.Deps) (http.Handler, error) {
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
		if cfg.TLSAddr == "" {
			return edge, nil
		}
		return startCustomerTLS(ctx, cfg, deps, opts.HTTPClient, edge)
	}
}

// startCustomerTLS starts per-domain certificates: the manager's renewal
// loop and the TLS listener for customer hosts. It returns the handler of the
// plain HTTP port, which answers ACME HTTP-01 challenges for hosts the core
// allows and serves the edge otherwise.
func startCustomerTLS(ctx context.Context, cfg edgeConfig, deps service.Deps, httpClient connect.HTTPClient, edge http.Handler) (http.Handler, error) {
	key, err := acmeissuer.ParseAccountKey(cfg.ACMEAccountKey)
	if err != nil {
		return nil, config.Invalid("ACME_ACCOUNT_KEY", "must be an ECDSA private key in PEM")
	}
	issuer, err := acmeissuer.New(acmeissuer.Config{DirectoryURL: cfg.ACMEDirectoryURL, Email: cfg.ACMEEmail, AccountKey: key})
	if err != nil {
		return nil, fmt.Errorf("edge: %w", err)
	}
	core, err := corerpc.New(httpClient, cfg.CoreURL, cfg.EdgeToken)
	if err != nil {
		return nil, fmt.Errorf("edge: %w", err)
	}
	managerDeps := edgecert.Deps{Core: core, Issuer: issuer, Clock: clock.Real{}, Logger: deps.Logger}
	if deps.Telemetry != nil {
		managerDeps.Meter = deps.Telemetry.Meter(edgeServiceName)
	}
	manager, err := edgecert.New(managerDeps)
	if err != nil {
		return nil, fmt.Errorf("edge: %w", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.TLSAddr)
	if err != nil {
		return nil, fmt.Errorf("edge: listen on CONCORD_TLS_ADDR: %w", err)
	}
	if cfg.TLSProxyProtocol {
		listener = edgecert.ProxyListener(listener)
	}
	runCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	var running sync.WaitGroup
	running.Add(2)
	go func() {
		defer running.Done()
		manager.Run(runCtx)
	}()
	go func() {
		defer running.Done()
		if err := manager.Serve(runCtx, listener, edge, tlsShutdownGrace); err != nil && runCtx.Err() == nil {
			deps.Logger.ErrorContext(runCtx, "customer TLS listener stopped", "error", err)
		}
	}()
	shutdown := func(context.Context) error {
		stop()
		running.Wait()
		return nil
	}
	if deps.OnShutdown != nil {
		deps.OnShutdown(shutdown)
	}
	return manager.Challenge(edge), nil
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
