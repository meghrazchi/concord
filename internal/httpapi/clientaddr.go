package httpapi

import (
	"net/http"
	"net/netip"

	"github.com/meghrazchi/concord/internal/platform/clientip"
)

// clientAddress resolves the client's address once per request
// (clientip.Resolve) and keeps it for the limits, the audit trail and, on
// every Mail Core call, the organization's IP allowlist.
func clientAddress(trusted []netip.Prefix, next http.Handler) http.Handler {
	return clientip.Middleware(trusted, next)
}

// remoteHost is the client address for limits and the audit trail: the
// one clientAddress resolved, or the TCP peer outside that middleware.
func remoteHost(r *http.Request) string {
	if a := clientip.From(r.Context()); a != "" {
		return a
	}
	return clientip.Peer(r)
}

// ParseTrustedProxies parses a comma-separated list of addresses and CIDR
// prefixes (CONCORD_TRUSTED_PROXIES). Empty yields none.
func ParseTrustedProxies(s string) ([]netip.Prefix, error) {
	return clientip.ParsePrefixes(s) //nolint:wrapcheck // the caller names the variable.
}
