package libdnszone

import (
	"net/http"

	"github.com/libdns/cloudflare"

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
		New: func(c map[string]string, hc *http.Client) (Provider, error) {
			return &cloudflare.Provider{APIToken: c["api_token"], HTTPClient: hc}, nil
		},
	}
}
