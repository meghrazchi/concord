package app

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/meghrazchi/concord/internal/core/certificate"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// validateCertificates checks CONCORD_EDGE_CERTIFICATES: certificates are
// served to the edge, so it needs the edge token, and a platform host to
// point the customers' CNAMEs at.
func (c *Config) validateCertificates() error {
	if !c.EdgeCertificates {
		return nil
	}
	if c.EdgeToken == "" {
		return config.Invalid("EDGE_CERTIFICATES", "needs CONCORD_EDGE_TOKEN: the edge obtains and serves the certificates")
	}
	return nil
}

// buildCertificates returns the certificate service, nil when
// CONCORD_EDGE_CERTIFICATES is off. The platform hosts come from the DNS
// configuration, with the plan's defaults filled in, so the purposes offered
// are exactly the records the plan gives customers.
func buildCertificates(cfg Config, drivers Drivers, dns domain.Config, clk ports.Clock, log *slog.Logger) (*certificate.Service, error) {
	if !cfg.EdgeCertificates {
		return nil, nil //nolint:nilnil // nil means automation is off
	}
	if drivers.Keys == nil {
		return nil, errors.New("app: CONCORD_EDGE_CERTIFICATES needs envelope encryption (the key manager seals the private keys)")
	}
	effective := dns.Effective()
	svc, err := certificate.New(certificate.Deps{
		Domains: drivers.Stores.Domains, Organizations: drivers.Stores.Organizations, Certificates: drivers.Stores.Certificates,
		Tx: drivers.Tx, Keys: drivers.Keys, Limiter: drivers.RateLimiter, Clock: clk, Logger: log, Meter: drivers.Meter,
		Config: certificate.Config{
			Enabled: true, MTASTSHost: effective.MTASTSHost, TrackingHost: strings.TrimSpace(effective.TrackingHost),
			AutoconfigHost: effective.AutoconfigHost,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("app: certificates: %w", err)
	}
	return svc, nil
}
