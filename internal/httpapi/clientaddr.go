package httpapi

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// clientAddrKey carries the resolved client address (see clientAddress).
type clientAddrKey struct{}

// maxForwardedHops bounds how many X-Forwarded-For entries are examined.
const maxForwardedHops = 20

// clientAddress resolves the client's address once per request: the TCP
// peer, or, when the peer is one of the trusted proxies (the ingress that
// terminates TLS behind the load balancer, which reads the PROXY protocol
// header and appends the real client to X-Forwarded-For), the right-most
// X-Forwarded-For entry that is not itself a trusted proxy. Entries left of
// it were written by the client and are never believed. With no trusted
// proxies the header is ignored entirely.
func clientAddress(trusted []netip.Prefix, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addr := resolveClient(trusted, r)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientAddrKey{}, addr)))
	})
}

func resolveClient(trusted []netip.Prefix, r *http.Request) string {
	peer := peerHost(r)
	if len(trusted) == 0 {
		return peer
	}
	hop, err := netip.ParseAddr(peer)
	if err != nil || !isTrusted(trusted, hop.Unmap()) {
		return peer
	}
	entries := forwardedFor(r.Header)
	for i := len(entries) - 1; i >= 0 && len(entries)-i <= maxForwardedHops; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(entries[i]))
		if err != nil {
			// Unparsable: stop at the last hop we could trust.
			break
		}
		a = a.Unmap()
		hop = a
		if !isTrusted(trusted, a) {
			return a.String()
		}
	}
	return hop.String()
}

// forwardedFor returns the X-Forwarded-For entries in order, across every
// header line.
func forwardedFor(h http.Header) []string {
	lines := h.Values("X-Forwarded-For")
	out := make([]string, 0, len(lines))
	for _, v := range lines {
		out = append(out, strings.Split(v, ",")...)
	}
	return out
}

func isTrusted(trusted []netip.Prefix, a netip.Addr) bool {
	for _, p := range trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func peerHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// remoteHost is the client address for limits and the audit trail: the
// one clientAddress resolved, or the TCP peer outside that middleware.
func remoteHost(r *http.Request) string {
	if a, ok := r.Context().Value(clientAddrKey{}).(string); ok {
		return a
	}
	return peerHost(r)
}

// ParseTrustedProxies parses a comma-separated list of addresses and CIDR
// prefixes (CONCORD_TRUSTED_PROXIES). Empty yields none.
func ParseTrustedProxies(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range strings.Split(s, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if p, err := netip.ParsePrefix(f); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(f)
		if err != nil {
			return nil, err //nolint:wrapcheck // the caller names the variable.
		}
		out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
	}
	return out, nil
}
