package libdnszone

import (
	"net/http"

	"github.com/libdns/cloudflare"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Cloudflare is the Cloudflare provider (api.cloudflare.com). The customer
// creates an API token with Zone:Read and DNS:Edit permissions restricted to
// the one zone. Failures are classified by HTTP status.
func Cloudflare() Factory {
	return Factory{
		Info: ports.DNSProviderInfo{
			Name: "cloudflare", Title: "Cloudflare",
			Fields: []ports.DNSCredentialField{{
				Name: "api_token", Required: true,
				Description: "A Cloudflare API token (not the global API key) with the Zone:Read and DNS:Edit permissions, restricted to this zone.",
			}},
		},
		// libdns/cloudflare finds an SRV record by name and type only (the
		// API has no content filter for it), so deleting one SRV record
		// would delete every SRV record at that name, including the
		// customer's own. SRV is read but never written.
		UnwritableTypes: []model.DNSRecordType{model.DNSTypeSRV},
		New: func(c map[string]string, hc *http.Client) (Provider, error) {
			return &cloudflare.Provider{APIToken: c["api_token"], HTTPClient: hc}, nil
		},
	}
}
