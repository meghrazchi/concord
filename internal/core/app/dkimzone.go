package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"golang.org/x/net/publicsuffix"

	"github.com/meghrazchi/concord/internal/core/dnsprovider"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// dkimZoneLabel is the first label of CONCORD_DNS_DKIM_ZONE: the platform
// publishes the keys of CNAME-delegated domains below _dk.<platform zone>
// (docs/DNS.md, "CNAME-delegated DKIM").
const dkimZoneLabel = "_dk"

// dkimZone returns CONCORD_DNS_DKIM_ZONE in lower case without a trailing
// dot; empty means CNAME-delegated DKIM is off.
func (c *Config) dkimZone() string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(c.DNSDKIMZone), "."))
}

// dkimProviderZone returns the provider zone that holds the _dk zone:
// CONCORD_DNS_DKIM_PROVIDER_ZONE, or the registrable domain of the _dk zone.
func (c *Config) dkimProviderZone() string {
	if zone := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(c.DNSDKIMProviderZone), ".")); zone != "" {
		return zone
	}
	zone := c.dkimZone()
	if registrable, err := publicsuffix.EffectiveTLDPlusOne(zone); err == nil {
		return registrable
	}
	return zone
}

// dkimCredentials parses CONCORD_DNS_DKIM_CREDENTIALS, a JSON object of the
// provider's credential fields (the same fields a customer connection
// takes, see GET /v1/dns-providers).
func (c *Config) dkimCredentials() (map[string]string, error) {
	var creds map[string]string
	if err := json.Unmarshal([]byte(c.DNSDKIMCredentials), &creds); err != nil || len(creds) == 0 {
		return nil, config.Invalid("DNS_DKIM_CREDENTIALS", "must be a JSON object of provider credential fields, for example {\"api_token\":\"...\"}")
	}
	return creds, nil
}

// validateDKIMZone checks the variables of CNAME-delegated DKIM: when
// CONCORD_DNS_DKIM_ZONE is set, the provider, its credentials and the DNS
// provider drivers are needed to publish the keys.
func (c *Config) validateDKIMZone() []error {
	zone := c.dkimZone()
	if zone == "" {
		if c.DNSDKIMProvider != "" || c.DNSDKIMProviderZone != "" || c.DNSDKIMCredentials != "" {
			return []error{config.Invalid("DNS_DKIM_ZONE", "is required with the other CONCORD_DNS_DKIM_* variables")}
		}
		return nil
	}
	var errs []error
	if label, _, _ := strings.Cut(zone, "."); label != dkimZoneLabel || !strings.Contains(zone, ".") {
		errs = append(errs, config.Invalid("DNS_DKIM_ZONE", "must be a name below the platform zone that starts with the label "+dkimZoneLabel+", for example _dk.concord.example"))
	}
	if providerZone := c.dkimProviderZone(); zone != providerZone && !strings.HasSuffix(zone, "."+providerZone) {
		errs = append(errs, config.Invalid("DNS_DKIM_PROVIDER_ZONE", "must be the DKIM zone or a parent of it"))
	}
	if !slices.Contains(c.dnsProviderList(), c.DNSDKIMProvider) {
		errs = append(errs, config.Invalid("DNS_DKIM_PROVIDER", "must be one of CONCORD_DNS_PROVIDERS (the provider that hosts the platform zone)"))
	}
	if _, err := c.dkimCredentials(); err != nil {
		errs = append(errs, err)
	}
	return errs
}

// buildKeyZone returns the writer of the _dk zone and the zone name for
// the domain configuration; both are empty when CNAME-delegated DKIM is
// off.
func buildKeyZone(cfg Config, drivers Drivers, log *slog.Logger) (domain.KeyZone, string, error) {
	zone := cfg.dkimZone()
	if zone == "" {
		return nil, "", nil
	}
	if drivers.DNSProviders == nil {
		return nil, "", errors.New("CONCORD_DNS_DKIM_ZONE: needs CONCORD_DNS_PROVIDERS")
	}
	creds, err := cfg.dkimCredentials()
	if err != nil {
		return nil, "", err
	}
	keyZone, err := dnsprovider.NewKeyZone(dnsprovider.KeyZoneConfig{
		Providers: drivers.DNSProviders, Provider: cfg.DNSDKIMProvider, Credentials: creds,
		Zone: cfg.dkimProviderZone(), DKZone: zone, Timeout: cfg.DNSProviderTimeout, Logger: log,
	})
	if err != nil {
		return nil, "", fmt.Errorf("CONCORD_DNS_DKIM_ZONE: %w", err)
	}
	return keyZone, zone, nil
}
