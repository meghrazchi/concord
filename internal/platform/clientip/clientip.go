// Package clientip resolves the address of the client behind a request and
// carries it from an adapter to the Mail Core, which enforces the
// organization's IP allowlist (setting security.ip_allowlist) with it.
//
// An adapter resolves the address once (Resolve), stores it in the request
// context (With) and wraps its core HTTP client (Forward), which sets
// Header on every core request from that context and removes any value
// that was there before, so a client can never name its own address. The
// core reads Header back into the context (With). The header is only as
// trustworthy as the caller, which is why the core is reachable by platform
// workloads alone (ADR-013).
package clientip

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// Header carries the end client's address on a Mail Core request.
const Header = "X-Concord-Client-Ip"

// maxForwardedHops bounds how many X-Forwarded-For entries are examined.
const maxForwardedHops = 20

type contextKey struct{}

// With returns a context carrying the client address; an empty address
// leaves ctx unchanged.
func With(ctx context.Context, address string) context.Context {
	if address == "" {
		return ctx
	}
	return context.WithValue(ctx, contextKey{}, address)
}

// From returns the client address stored by With, or "" when unknown.
func From(ctx context.Context) string {
	address, ok := ctx.Value(contextKey{}).(string)
	if !ok {
		return ""
	}
	return address
}

// Doer is an HTTP client (connect.HTTPClient has the same method).
type Doer interface {
	Do(req *http.Request) (*http.Response, error)
}

type forwarder struct{ next Doer }

// Forward wraps the HTTP client an adapter calls the Mail Core with.
func Forward(next Doer) Doer { return forwarder{next: next} }

// Do implements Doer.
func (f forwarder) Do(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Del(Header)
	if address := From(req.Context()); address != "" { //nolint:contextcheck // the request's own context.
		req.Header.Set(Header, address)
	}
	return f.next.Do(req) //nolint:wrapcheck // transparent wrapper.
}

// Middleware resolves the client address of every request (see Resolve),
// stores it in the request context and puts it in Header, replacing
// whatever the client sent, for code that only sees the headers (the MCP
// tool handlers).
func Middleware(trusted []netip.Prefix, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		address := Resolve(trusted, r)
		out := r.WithContext(With(r.Context(), address))
		out.Header = r.Header.Clone()
		if out.Header == nil {
			out.Header = http.Header{}
		}
		out.Header.Set(Header, address)
		next.ServeHTTP(w, out)
	})
}

// Resolve returns the client's address: the TCP peer, or, when the peer is
// one of the trusted proxies (the ingress that terminates TLS behind the
// load balancer and appends the real client to X-Forwarded-For), the
// right-most X-Forwarded-For entry that is not itself a trusted proxy.
// Entries left of it were written by the client and are never believed.
// With no trusted proxies the header is ignored entirely.
func Resolve(trusted []netip.Prefix, r *http.Request) string {
	peer := Peer(r)
	if len(trusted) == 0 {
		return peer
	}
	hop, err := netip.ParseAddr(peer)
	if err != nil || !contains(trusted, hop.Unmap()) {
		return peer
	}
	entries := forwardedFor(r.Header)
	for i := len(entries) - 1; i >= 0 && len(entries)-i <= maxForwardedHops; i-- {
		address, err := netip.ParseAddr(strings.TrimSpace(entries[i]))
		if err != nil {
			// Unparsable: stop at the last hop we could trust.
			break
		}
		address = address.Unmap()
		hop = address
		if !contains(trusted, address) {
			return address.String()
		}
	}
	return hop.String()
}

// Peer returns the host of the TCP peer.
func Peer(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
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

func contains(prefixes []netip.Prefix, address netip.Addr) bool {
	for _, p := range prefixes {
		if p.Contains(address) {
			return true
		}
	}
	return false
}

// ParsePrefixes parses a comma-separated list of addresses and CIDR
// prefixes. Empty yields none.
func ParsePrefixes(list string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, field := range strings.Split(list, ",") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		if p, err := netip.ParsePrefix(field); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(field)
		if err != nil {
			return nil, err //nolint:wrapcheck // the caller names the variable.
		}
		out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
	}
	return out, nil
}
