package app

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/certificate"
	"github.com/meghrazchi/concord/internal/core/contact"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/tracking"
	"github.com/meghrazchi/concord/internal/core/unsubscribe"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// unsubscribeEnabled reports whether the platform's one-click headers are
// configured (both variables set).
func (c *Config) unsubscribeEnabled() bool {
	return strings.TrimSpace(c.UnsubscribeSecrets) != "" && strings.TrimSpace(c.UnsubscribeBaseURL) != ""
}

// unsubscribeHeaders builds the header builder of
// CONCORD_UNSUBSCRIBE_SECRETS and CONCORD_UNSUBSCRIBE_BASE_URL; nil when
// they are not set.
func (c *Config) unsubscribeHeaders() (*unsubscribe.Headers, *unsubscribe.Codec, error) {
	if !c.unsubscribeEnabled() {
		return nil, nil, nil
	}
	codec, err := unsubscribe.ParseSecrets(c.UnsubscribeSecrets)
	if err != nil {
		return nil, nil, fmt.Errorf("CONCORD_UNSUBSCRIBE_SECRETS: %w", err)
	}
	h, err := unsubscribe.NewHeaders(codec, strings.TrimSpace(c.UnsubscribeBaseURL), c.Env != config.EnvProd)
	if err != nil {
		return nil, nil, fmt.Errorf("CONCORD_UNSUBSCRIBE_BASE_URL: %w", err)
	}
	return h, codec, nil
}

// mxHosts parses CONCORD_DNS_MX_HOSTS (empty uses the plan's defaults).
func (c *Config) mxHosts() []string {
	var out []string
	for h := range strings.SplitSeq(c.DNSMXHosts, ",") {
		if h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), ".")); h != "" {
			out = append(out, h)
		}
	}
	return out
}

// validateEdge checks the edge token, the unsubscribe variables and the
// MTA-STS variables.
func (c *Config) validateEdge() []error {
	var errs []error
	if c.EdgeToken != "" {
		if len(c.EdgeToken) < rpc.MinServiceTokenBytes {
			errs = append(errs, config.Invalid("EDGE_TOKEN", "must be at least 32 bytes"))
		}
		if c.EdgeToken == c.WorkerToken || c.EdgeToken == c.ConsoleToken {
			errs = append(errs, config.Invalid("EDGE_TOKEN", "must differ from CONCORD_WORKER_TOKEN and CONCORD_CONSOLE_TOKEN"))
		}
	}
	if err := c.validateUnsubscribe(); err != nil {
		errs = append(errs, err)
	}
	if c.MTASTSEnforceAfter < 0 {
		errs = append(errs, config.Invalid("MTA_STS_ENFORCE_AFTER", "must not be negative (0 uses the default, 336h)"))
	}
	for _, h := range c.mxHosts() {
		if _, err := domain.NormalizeName(h); err != nil || !strings.Contains(h, ".") {
			errs = append(errs, config.Invalid("DNS_MX_HOSTS", "must be comma-separated host names"))
			break
		}
	}
	if err := c.validateCertificates(); err != nil {
		errs = append(errs, err)
	}
	return append(errs, c.validateMailClientHosts()...)
}

// validateMailClientHosts checks the single host names of mail-client
// autoconfig; each may be empty (the default).
func (c *Config) validateMailClientHosts() []error {
	hosts := []struct{ name, value string }{
		{"DNS_AUTOCONFIG_HOST", c.DNSAutoconfigHost},
		{"DNS_IMAP_HOST", c.DNSIMAPHost},
		{"DNS_POP3_HOST", c.DNSPOP3Host},
		{"DNS_SMTP_HOST", c.DNSSubmissionHost},
	}
	var errs []error
	for _, h := range hosts {
		host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h.value), "."))
		if host == "" {
			continue
		}
		if _, err := domain.NormalizeName(host); err != nil || !strings.Contains(host, ".") {
			errs = append(errs, config.Invalid(h.name, "must be a host name such as imap.example.com"))
		}
	}
	return errs
}

// validateUnsubscribe checks CONCORD_UNSUBSCRIBE_SECRETS and
// CONCORD_UNSUBSCRIBE_BASE_URL: both or neither, well formed.
func (c *Config) validateUnsubscribe() error {
	secrets, base := strings.TrimSpace(c.UnsubscribeSecrets), strings.TrimSpace(c.UnsubscribeBaseURL)
	switch {
	case secrets == "" && base == "":
		return nil
	case secrets == "":
		return config.Invalid("UNSUBSCRIBE_SECRETS", "is required with CONCORD_UNSUBSCRIBE_BASE_URL")
	case base == "":
		return config.Invalid("UNSUBSCRIBE_BASE_URL", "is required with CONCORD_UNSUBSCRIBE_SECRETS")
	}
	if _, err := unsubscribe.ParseSecrets(secrets); err != nil {
		return config.Invalid("UNSUBSCRIBE_SECRETS", "must be comma-separated secrets of at least 32 bytes each")
	}
	if _, _, err := c.unsubscribeHeaders(); err != nil {
		return config.Invalid("UNSUBSCRIBE_BASE_URL",
			"must be the edge's base URL, such as https://unsub.example.com (https when CONCORD_ENV=prod, no path)")
	}
	return nil
}

// addEdgeService serves EdgeService when CONCORD_EDGE_TOKEN is set: the
// one-click unsubscribe use case (when the unsubscribe variables are set
// too), click and open tracking (when the tracking variables are set) and
// MTA-STS policies of verified domains.
func (c *Core) addEdgeService(cfg Config, services *rpc.Services, drivers Drivers, doms *domain.Service, certs *certificate.Service, codec *unsubscribe.Codec,
	trackingSvc *tracking.Service, contacts *contact.Service, ids ports.IDGenerator, clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
) error {
	if cfg.EdgeToken == "" {
		return nil
	}
	auth, err := rpc.NewServiceToken(rpc.EdgeService, cfg.EdgeToken)
	if err != nil {
		return fmt.Errorf("CONCORD_EDGE_TOKEN: %w", err)
	}
	var unsub rpc.UnsubscribeUseCases
	if codec != nil {
		svc, err := unsubscribe.NewService(unsubscribe.Deps{
			Tx: drivers.Tx, Codec: codec, IDs: ids, Clock: clk, Audit: rec, Logger: log, Meter: drivers.Meter,
		})
		if err != nil {
			return fmt.Errorf("app: unsubscribe: %w", err)
		}
		unsub = svc
	}
	services.EdgeAuthenticator = auth
	handler := rpc.NewEdgeHandler(unsub, doms, doms, log)
	if trackingSvc != nil {
		handler.WithTracking(trackingSvc)
	}
	if codec != nil && contacts != nil {
		handler.WithContactConfirmation(contacts)
	}
	if c.BillingAccount != nil {
		handler.WithBillingWebhook(c.BillingAccount)
	}
	services.Edge = handler
	if certs != nil {
		services.Certificate = rpc.NewCertificateHandler(certs, log)
	}
	return nil
}
