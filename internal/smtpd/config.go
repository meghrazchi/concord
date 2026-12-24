package smtpd

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/clientip"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/platform/workload"
)

// ServiceName is the default CONCORD_SERVICE_NAME of the binary.
const ServiceName = "concord-smtp"

// Config is concord-smtp's configuration. Variables carry the CONCORD_ prefix.
type Config struct {
	config.Base

	// CoreURL is the Mail Core base URL (CONCORD_CORE_URL), for example
	// http://core:8080.
	CoreURL string `env:"CORE_URL"`
	// Hostname is announced in the greeting (CONCORD_SMTP_HOSTNAME).
	Hostname string `env:"SMTP_HOSTNAME" envDefault:"localhost"`
	// SubmissionAddr is the STARTTLS listener (CONCORD_SMTP_SUBMISSION_ADDR);
	// empty disables it.
	SubmissionAddr string `env:"SMTP_SUBMISSION_ADDR" envDefault:":587"`
	// SMTPSAddr is the implicit-TLS listener (CONCORD_SMTP_SMTPS_ADDR); empty
	// disables it.
	SMTPSAddr string `env:"SMTP_SMTPS_ADDR" envDefault:":465"`
	// TLSCertFile and TLSKeyFile are PEM files, reloaded when they change
	// (CONCORD_SMTP_TLS_CERT_FILE, CONCORD_SMTP_TLS_KEY_FILE). Without them a
	// self-signed certificate is generated, in dev only.
	TLSCertFile string `env:"SMTP_TLS_CERT_FILE"`
	TLSKeyFile  string `env:"SMTP_TLS_KEY_FILE"`
	// TLSReloadInterval is how often the certificate files are checked
	// (CONCORD_SMTP_TLS_RELOAD_INTERVAL).
	TLSReloadInterval time.Duration `env:"SMTP_TLS_RELOAD_INTERVAL" envDefault:"30s"`
	// RelayAddr is the in-cluster mailbox relay listener
	// (CONCORD_SMTP_RELAY_ADDR, for example ":2525"): implicit TLS with
	// required client certificates, for Stalwart's outbound relay
	// (docs/SMTP.md §9). Empty, the default, disables the relay, and none of
	// the other CONCORD_SMTP_RELAY_* variables nor CONCORD_RELAY_TOKEN may be
	// set. Never expose it outside the cluster.
	RelayAddr string `env:"SMTP_RELAY_ADDR"`
	// RelayTLSCertFile and RelayTLSKeyFile are the relay's own PEM
	// certificate and key, reloaded when they change
	// (CONCORD_SMTP_RELAY_TLS_CERT_FILE, CONCORD_SMTP_RELAY_TLS_KEY_FILE).
	// The certificate must be valid for the name the relay is reached by
	// (the in-cluster service name). Required outside dev; in dev without
	// them the listener certificate of the public ports is used.
	RelayTLSCertFile string `env:"SMTP_RELAY_TLS_CERT_FILE"`
	RelayTLSKeyFile  string `env:"SMTP_RELAY_TLS_KEY_FILE"`
	// RelayClientCAFile is the PEM bundle of the CAs that issue relay client
	// certificates (CONCORD_SMTP_RELAY_CLIENT_CA_FILE); read at start.
	RelayClientCAFile string `env:"SMTP_RELAY_CLIENT_CA_FILE"`
	// RelayAllowedClients lists the client identities allowed to relay,
	// comma-separated: SPIFFE IDs (spiffe://trust-domain/path, URI SAN) or
	// DNS names (DNS SAN) (CONCORD_SMTP_RELAY_ALLOWED_CLIENTS).
	RelayAllowedClients []string `env:"SMTP_RELAY_ALLOWED_CLIENTS"`
	// RelayMaxConnections caps open relay connections, apart from
	// MaxConnections (CONCORD_SMTP_RELAY_MAX_CONNECTIONS).
	RelayMaxConnections int `env:"SMTP_RELAY_MAX_CONNECTIONS" envDefault:"200"`
	// RelayToken authenticates the relay to the Mail Core's
	// MailboxRelayService (CONCORD_RELAY_TOKEN, at least 32 bytes, the value
	// the core is configured with). It is a service token, not a tenant key.
	RelayToken string `env:"RELAY_TOKEN"`
	// MaxMessageBytes is the advertised SIZE (CONCORD_MAX_MESSAGE_BYTES).
	MaxMessageBytes int64 `env:"MAX_MESSAGE_BYTES" envDefault:"26214400"`
	// MaxConnections caps open SMTP connections (CONCORD_SMTP_MAX_CONNECTIONS).
	MaxConnections int `env:"SMTP_MAX_CONNECTIONS" envDefault:"1000"`
	// MaxConnsPerIP caps open SMTP connections per client IP
	// (CONCORD_SMTP_MAX_CONNECTIONS_PER_IP). The pod must see real client
	// addresses: through the PROXY protocol (ProxyTrustedCIDRs) or a load
	// balancer that keeps source addresses (externalTrafficPolicy: Local).
	// Behind source NAT every client shares this cap and the AUTH lockout.
	MaxConnsPerIP int `env:"SMTP_MAX_CONNECTIONS_PER_IP" envDefault:"20"`
	// ProxyTrustedCIDRs lists the load balancer addresses (CIDRs or IPs,
	// comma-separated) that must open every connection with a PROXY protocol
	// v1 or v2 header (CONCORD_SMTP_PROXY_TRUSTED_CIDRS). Empty, the default,
	// disables the PROXY protocol. Connections from other peers are never
	// parsed as PROXY.
	ProxyTrustedCIDRs []string `env:"SMTP_PROXY_TRUSTED_CIDRS"`
	// ProxyHeaderTimeout bounds the wait for the PROXY header of a trusted
	// peer (CONCORD_SMTP_PROXY_HEADER_TIMEOUT).
	ProxyHeaderTimeout time.Duration `env:"SMTP_PROXY_HEADER_TIMEOUT" envDefault:"5s"`
	// MaxConnsPerKey caps authenticated connections per credential
	// (CONCORD_SMTP_MAX_CONNECTIONS_PER_KEY).
	MaxConnsPerKey int `env:"SMTP_MAX_CONNECTIONS_PER_KEY" envDefault:"20"`
	// AuthDeadline bounds the time from connect to AUTH
	// (CONCORD_SMTP_AUTH_DEADLINE).
	AuthDeadline time.Duration `env:"SMTP_AUTH_DEADLINE" envDefault:"60s"`
	// IdleTimeout bounds the wait for a command (CONCORD_SMTP_IDLE_TIMEOUT).
	IdleTimeout time.Duration `env:"SMTP_IDLE_TIMEOUT" envDefault:"60s"`
	// DataTimeout bounds each read during DATA (CONCORD_SMTP_DATA_TIMEOUT).
	DataTimeout time.Duration `env:"SMTP_DATA_TIMEOUT" envDefault:"5m"`
}

// Validate checks the SMTP variables (config.Load validates the embedded
// Base separately).
func (c *Config) Validate() error {
	return errors.Join(c.validateEndpoints(), c.validateTLS(), c.validateLimits(), c.validateProxy(), c.validateRelay())
}

// minRelayTokenBytes is the shortest accepted CONCORD_RELAY_TOKEN, as in the
// core (rpc.MinServiceTokenBytes; smtpd never imports internal/core).
const minRelayTokenBytes = 32

// validateRelay checks the relay variables: all of them when the relay is
// enabled, none otherwise (a half-configured relay must fail at start, not
// silently stay off).
func (c *Config) validateRelay() error {
	if c.RelayAddr == "" {
		var stray []string
		for key, set := range map[string]bool{
			"SMTP_RELAY_TLS_CERT_FILE": c.RelayTLSCertFile != "", "SMTP_RELAY_TLS_KEY_FILE": c.RelayTLSKeyFile != "",
			"SMTP_RELAY_CLIENT_CA_FILE": c.RelayClientCAFile != "", "SMTP_RELAY_ALLOWED_CLIENTS": len(c.RelayAllowedClients) > 0,
			"RELAY_TOKEN": c.RelayToken != "",
		} {
			if set {
				stray = append(stray, "CONCORD_"+key)
			}
		}
		slices.Sort(stray)
		if len(stray) > 0 {
			return config.Invalid("SMTP_RELAY_ADDR", "must be set when "+strings.Join(stray, ", ")+" is set")
		}
		return nil
	}
	var errs []error
	if _, _, err := net.SplitHostPort(c.RelayAddr); err != nil {
		errs = append(errs, config.Invalid("SMTP_RELAY_ADDR", "must be host:port or :port"))
	}
	if (c.RelayTLSCertFile == "") != (c.RelayTLSKeyFile == "") {
		errs = append(errs, config.Invalid("SMTP_RELAY_TLS_CERT_FILE", "must be set together with CONCORD_SMTP_RELAY_TLS_KEY_FILE"))
	}
	if c.RelayTLSCertFile == "" && c.Env != config.EnvDev {
		errs = append(errs, config.Invalid("SMTP_RELAY_TLS_CERT_FILE", "is required outside dev"))
	}
	if c.RelayClientCAFile == "" {
		errs = append(errs, config.Invalid("SMTP_RELAY_CLIENT_CA_FILE", "is required with the relay"))
	}
	if len(c.RelayAllowedClients) == 0 {
		errs = append(errs, config.Invalid("SMTP_RELAY_ALLOWED_CLIENTS", "is required with the relay (a SPIFFE ID or DNS name per client)"))
	}
	if len(c.RelayToken) < minRelayTokenBytes {
		errs = append(errs, config.Invalid("RELAY_TOKEN", "is required with the relay and must be at least 32 bytes"))
	}
	if c.RelayMaxConnections < 1 || c.RelayMaxConnections > 100_000 {
		errs = append(errs, config.Invalid("SMTP_RELAY_MAX_CONNECTIONS", "must be between 1 and 100000"))
	}
	return errors.Join(errs...)
}

func (c *Config) validateProxy() error {
	var errs []error
	if _, err := ParseTrustedCIDRs(c.ProxyTrustedCIDRs); err != nil {
		errs = append(errs, config.Invalid("SMTP_PROXY_TRUSTED_CIDRS", err.Error()))
	}
	if c.ProxyHeaderTimeout <= 0 || c.ProxyHeaderTimeout > time.Minute {
		errs = append(errs, config.Invalid("SMTP_PROXY_HEADER_TIMEOUT", "must be greater than 0s and at most 1m"))
	}
	return errors.Join(errs...)
}

func (c *Config) validateEndpoints() error {
	var errs []error
	if u, err := url.Parse(c.CoreURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, config.Invalid("CORE_URL", "must be an http(s) URL, for example http://core:8080"))
	}
	if c.Hostname == "" || strings.ContainsAny(c.Hostname, " \t\r\n") {
		errs = append(errs, config.Invalid("SMTP_HOSTNAME", "must be a host name without whitespace"))
	}
	if c.SubmissionAddr == "" && c.SMTPSAddr == "" {
		errs = append(errs, config.Invalid("SMTP_SUBMISSION_ADDR", "at least one of it and CONCORD_SMTP_SMTPS_ADDR must be set"))
	}
	for key, addr := range map[string]string{"SMTP_SUBMISSION_ADDR": c.SubmissionAddr, "SMTP_SMTPS_ADDR": c.SMTPSAddr} {
		if _, _, err := net.SplitHostPort(addr); addr != "" && err != nil {
			errs = append(errs, config.Invalid(key, "must be host:port or :port"))
		}
	}
	return errors.Join(errs...)
}

func (c *Config) validateTLS() error {
	switch {
	case (c.TLSCertFile == "") != (c.TLSKeyFile == ""):
		return config.Invalid("SMTP_TLS_CERT_FILE", "must be set together with CONCORD_SMTP_TLS_KEY_FILE")
	case c.TLSCertFile == "" && c.Env != config.EnvDev:
		return config.Invalid("SMTP_TLS_CERT_FILE", "is required outside dev")
	default:
		return nil
	}
}

func (c *Config) validateLimits() error {
	var errs []error
	if c.MaxMessageBytes < 1<<10 || c.MaxMessageBytes > 1<<30 {
		errs = append(errs, config.Invalid("MAX_MESSAGE_BYTES", "must be between 1 KiB and 1 GiB"))
	}
	if c.MaxConnections < 1 || c.MaxConnections > 1_000_000 {
		errs = append(errs, config.Invalid("SMTP_MAX_CONNECTIONS", "must be between 1 and 1000000"))
	}
	for key, n := range map[string]int{"SMTP_MAX_CONNECTIONS_PER_IP": c.MaxConnsPerIP, "SMTP_MAX_CONNECTIONS_PER_KEY": c.MaxConnsPerKey} {
		if n < 1 || n > 100_000 {
			errs = append(errs, config.Invalid(key, "must be between 1 and 100000"))
		}
	}
	for key, d := range map[string]time.Duration{
		"SMTP_TLS_RELOAD_INTERVAL": c.TLSReloadInterval, "SMTP_IDLE_TIMEOUT": c.IdleTimeout, "SMTP_DATA_TIMEOUT": c.DataTimeout,
		"SMTP_AUTH_DEADLINE": c.AuthDeadline,
	} {
		if d <= 0 || d > time.Hour {
			errs = append(errs, config.Invalid(key, "must be greater than 0s and at most 1h"))
		}
	}
	return errors.Join(errs...)
}

// TLSConfig builds the listener TLS configuration: the configured files with
// reload, or in dev without files an ephemeral self-signed certificate.
func (c *Config) TLSConfig(clk clock.Clock, log *slog.Logger) (*tls.Config, error) {
	if c.TLSCertFile != "" {
		r, err := NewCertReloader(c.TLSCertFile, c.TLSKeyFile, clk, c.TLSReloadInterval, log)
		if err != nil {
			return nil, err
		}
		return NewTLSConfig(r.GetCertificate), nil
	}
	if c.Env != config.EnvDev {
		return nil, errors.New("smtpd: a TLS certificate is required outside dev")
	}
	if clk == nil {
		clk = clock.Real{}
	}
	cert, err := SelfSignedCertificate(c.Hostname, clk.Now())
	if err != nil {
		return nil, err
	}
	if log != nil {
		log.Warn("smtp using an ephemeral self-signed certificate (dev only)")
	}
	return NewTLSConfig(func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &cert, nil }), nil
}

// RelayOptions builds the relay listener options, or nil when the relay is
// disabled. It reads the client CA bundle and the relay certificate; tlsCfg
// is the public listener configuration, used in dev when the relay has no
// certificate of its own.
func (c *Config) RelayOptions(clk clock.Clock, log *slog.Logger, tlsCfg *tls.Config, relay MessageRelayer) (*RelayOptions, error) {
	if c.RelayAddr == "" {
		return nil, nil //nolint:nilnil // the relay is disabled: no options and no error
	}
	clients, err := LoadClientVerifier(c.RelayClientCAFile, c.RelayAllowedClients, clk)
	if err != nil {
		return nil, err
	}
	certificate := tlsCfg.GetCertificate
	if c.RelayTLSCertFile != "" {
		reloader, err := NewCertReloader(c.RelayTLSCertFile, c.RelayTLSKeyFile, clk, c.TLSReloadInterval, log)
		if err != nil {
			return nil, err
		}
		certificate = reloader.GetCertificate
	}
	return &RelayOptions{
		Addr: c.RelayAddr, Certificate: certificate, Clients: clients, Messages: relay,
		Token: c.RelayToken, MaxConnections: c.RelayMaxConnections,
	}, nil
}

// NewCoreHTTPClient returns the HTTP client for Mail Core calls. http:// URLs
// use HTTP/2 with prior knowledge (h2c, as served by internal/platform/server)
// so SubmitMessage streams without buffering; https:// URLs negotiate HTTP/2
// or HTTP/1.1. Call deadlines come from contexts, not from the client.
func NewCoreHTTPClient(coreURL string) *http.Client {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          100,
		ExpectContinueTimeout: time.Second,
	}
	var p http.Protocols
	if strings.HasPrefix(coreURL, "http://") {
		p.SetUnencryptedHTTP2(true)
	} else {
		p.SetHTTP1(true)
		p.SetHTTP2(true)
	}
	transport.Protocols = &p
	return &http.Client{Transport: transport}
}

// Setup returns the service.Setup hook of concord-smtp: it builds the core
// clients and the server, starts the SMTP listeners, registers readiness and
// a shutdown hook that drains open sessions. The public HTTP handler is nil
// (concord-smtp serves no HTTP API; health is on the admin port).
func Setup(cfg Config) service.Setup {
	return func(ctx context.Context, deps service.Deps) (http.Handler, error) {
		clk := clock.Real{}
		tlsCfg, err := cfg.TLSConfig(clk, deps.Logger)
		if err != nil {
			return nil, err
		}
		otel, err := deps.Telemetry.ConnectClientInterceptor()
		if err != nil {
			return nil, fmt.Errorf("smtpd: %w", err)
		}
		proxies, err := ParseTrustedCIDRs(cfg.ProxyTrustedCIDRs)
		if err != nil {
			return nil, config.Invalid("SMTP_PROXY_TRUSTED_CIDRS", err.Error())
		}
		httpClient := clientip.Forward(workload.Wrap(NewCoreHTTPClient(cfg.CoreURL), cfg.WorkloadTokenFile))
		relay, err := cfg.RelayOptions(clk, deps.Logger, tlsCfg,
			corev1connect.NewMailboxRelayServiceClient(httpClient, cfg.CoreURL, connect.WithInterceptors(otel)))
		if err != nil {
			return nil, err
		}
		srv, err := New(Options{
			Relay:           relay,
			Hostname:        cfg.Hostname,
			SubmissionAddr:  cfg.SubmissionAddr,
			SMTPSAddr:       cfg.SMTPSAddr,
			TLSConfig:       tlsCfg,
			Credentials:     corev1connect.NewCredentialServiceClient(httpClient, cfg.CoreURL, connect.WithInterceptors(otel)),
			Messages:        corev1connect.NewMessageServiceClient(httpClient, cfg.CoreURL, connect.WithInterceptors(otel)),
			Clock:           clk,
			Logger:          deps.Logger,
			Meter:           deps.Telemetry.Meter("github.com/meghrazchi/concord/internal/smtpd"),
			Tracer:          deps.Telemetry.Tracer("github.com/meghrazchi/concord/internal/smtpd"),
			MaxMessageBytes: cfg.MaxMessageBytes,
			MaxConnections:  cfg.MaxConnections,
			MaxConnsPerIP:   cfg.MaxConnsPerIP,
			MaxConnsPerKey:  cfg.MaxConnsPerKey,
			AuthDeadline:    cfg.AuthDeadline,
			IdleTimeout:     cfg.IdleTimeout,
			DataTimeout:     cfg.DataTimeout,

			ProxyTrustedCIDRs:  proxies,
			ProxyHeaderTimeout: cfg.ProxyHeaderTimeout,
		})
		if err != nil {
			return nil, err
		}
		if err := srv.Start(ctx); err != nil {
			return nil, err
		}
		deps.OnShutdown(srv.Shutdown)
		if err := deps.Health.Register("smtp", srv.Ready); err != nil {
			return nil, errors.Join(fmt.Errorf("smtpd: register readiness: %w", err), srv.Shutdown(ctx))
		}
		return http.NotFoundHandler(), nil
	}
}
