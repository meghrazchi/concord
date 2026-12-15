package app

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/dnsprovider"
	"github.com/meghrazchi/concord/internal/core/dnszone/libdnszone"
	dnszonememory "github.com/meghrazchi/concord/internal/core/dnszone/memory"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// DNS provider drivers (CONCORD_DNS_PROVIDERS).
const (
	dnsCloudflare   = "cloudflare"
	dnsHetzner      = "hetzner"
	dnsRoute53      = "route53"
	dnsDigitalOcean = "digitalocean"
	dnsAzure        = "azure"
)

// dnsProviderNames are the provider drivers CONCORD_DNS_PROVIDERS accepts.
var dnsProviderNames = []string{dnsCloudflare, dnsHetzner, dnsRoute53, dnsDigitalOcean, dnsAzure, dnszonememory.Name}

// Bounds of CONCORD_DNS_PROVIDER_TIMEOUT. The timeout bounds the read,
// delete and append of one apply together; the upper bound keeps an apply
// with its verification inside concord-api's 30 s write timeout in the
// common case, and a rare restore inside rpc.DNSProviderWriteTimeout.
const (
	minDNSProviderTimeout = time.Second
	maxDNSProviderTimeout = 25 * time.Second
)

// dnsProviderList returns the configured provider names, trimmed, without
// empty entries.
func (c *Config) dnsProviderList() []string {
	var out []string
	for n := range strings.SplitSeq(c.DNSProviders, ",") {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// validateDNSProviders checks CONCORD_DNS_PROVIDERS and
// CONCORD_DNS_PROVIDER_TIMEOUT.
func (c *Config) validateDNSProviders() []error {
	names := c.dnsProviderList()
	if len(names) == 0 {
		return nil
	}
	var errs []error
	seen := map[string]bool{}
	for _, n := range names {
		switch {
		case !slices.Contains(dnsProviderNames, n):
			errs = append(errs, config.Invalid("DNS_PROVIDERS", "entries must be one of "+strings.Join(dnsProviderNames, ", ")))
		case seen[n]:
			errs = append(errs, config.Invalid("DNS_PROVIDERS", "lists "+n+" twice"))
		case n == dnszonememory.Name && c.Env == config.EnvProd:
			errs = append(errs, config.Invalid("DNS_PROVIDERS", "memory is not allowed when CONCORD_ENV=prod"))
		}
		seen[n] = true
	}
	if c.DNSProviderTimeout < minDNSProviderTimeout || c.DNSProviderTimeout > maxDNSProviderTimeout {
		errs = append(errs, config.Invalid("DNS_PROVIDER_TIMEOUT", fmt.Sprintf("must be between %s and %s", minDNSProviderTimeout, maxDNSProviderTimeout)))
	}
	return errs
}

// buildDNSProviders returns the provider registry of CONCORD_DNS_PROVIDERS
// (nil when it is empty). The memory driver cannot be combined with the
// others: it is a separate registry for development and tests.
func buildDNSProviders(cfg Config) (ports.DNSProviders, error) {
	names := cfg.dnsProviderList()
	if len(names) == 0 {
		return nil, nil //nolint:nilnil // nil disables DNS provider automation
	}
	if slices.Contains(names, dnszonememory.Name) {
		if len(names) > 1 {
			return nil, fmt.Errorf("CONCORD_DNS_PROVIDERS: %s cannot be combined with other providers", dnszonememory.Name)
		}
		return dnszonememory.New(), nil
	}
	factories := make([]libdnszone.Factory, 0, len(names))
	for _, n := range names {
		switch n {
		case dnsCloudflare:
			factories = append(factories, libdnszone.Cloudflare())
		case dnsHetzner:
			factories = append(factories, libdnszone.Hetzner())
		case dnsRoute53:
			factories = append(factories, libdnszone.Route53())
		case dnsDigitalOcean:
			factories = append(factories, libdnszone.DigitalOcean())
		case dnsAzure:
			factories = append(factories, libdnszone.Azure())
		default:
			return nil, fmt.Errorf("CONCORD_DNS_PROVIDERS=%q: unknown provider", n)
		}
	}
	reg, err := libdnszone.New(libdnszone.Options{Timeout: cfg.DNSProviderTimeout}, factories...)
	if err != nil {
		return nil, fmt.Errorf("CONCORD_DNS_PROVIDERS: %w", err)
	}
	return reg, nil
}

// buildDNSProviderService wires DNS provider automation; nil when no
// provider is enabled or envelope encryption is disabled (credentials are
// sealed).
func buildDNSProviderService(cfg Config, drivers Drivers, doms *domain.Service, ids ports.IDGenerator, clk clock.Clock,
	rec *audit.Recorder, log *slog.Logger,
) (*dnsprovider.Service, error) {
	if drivers.DNSProviders == nil {
		return nil, nil //nolint:nilnil // disabled
	}
	if drivers.Keys == nil {
		log.Warn("DNS provider automation is disabled: CONCORD_KEYS_DRIVER is required to seal provider credentials")
		return nil, nil //nolint:nilnil // disabled
	}
	svc, err := dnsprovider.New(dnsprovider.Deps{
		Connections: drivers.Stores.DNSConnections, Domains: doms, Providers: drivers.DNSProviders, Tx: drivers.Tx,
		Idempotency: drivers.Stores.Idempotency, Keys: drivers.Keys, IDs: ids, Clock: clk, Audit: rec, Logger: log,
		Timeout: cfg.DNSProviderTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("app: dns providers: %w", err)
	}
	return svc, nil
}
