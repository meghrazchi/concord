// Package netguard decides which IP addresses Concord may connect to on
// behalf of a customer (webhook endpoints today; inbound routes, BIMI and DNS
// provider URLs later). It is the SSRF guard of docs/THREAT_MODEL.md T12:
// only public unicast addresses are allowed, so a customer URL can never
// reach loopback, private networks, the cloud metadata service, CGNAT,
// link-local, multicast, documentation or reserved ranges, for IPv4 and IPv6
// (including IPv4-mapped, IPv4-compatible, NAT64, 6to4 and Teredo forms that
// embed an IPv4 address).
//
// Check the address that is actually connected to (Policy.Control in a
// net.Dialer), not only the result of an earlier lookup, so DNS rebinding
// between validation and delivery is defeated.
package netguard

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"syscall"
)

// ErrBlocked is matched (errors.Is) by every refusal.
var ErrBlocked = errors.New("netguard: address is not allowed")

// BlockedError names the refused range; it never includes the URL.
type BlockedError struct {
	// Addr is the refused address.
	Addr netip.Addr
	// Range describes why, for example "private (RFC 1918)".
	Range string
}

func (e *BlockedError) Error() string {
	return fmt.Sprintf("netguard: %s is in a blocked range: %s", e.Addr, e.Range)
}

// Is makes errors.Is(err, ErrBlocked) true.
func (e *BlockedError) Is(target error) bool { return target == ErrBlocked }

type block struct {
	prefix netip.Prefix
	name   string
	// dev is true for ranges a development policy (AllowPrivate) permits.
	dev bool
}

func mustBlock(cidr, name string, dev bool) block {
	return block{prefix: netip.MustParsePrefix(cidr), name: name, dev: dev}
}

// blocked lists every non-public range. IPv4 ranges are matched against the
// unmapped address.
var blocked = []block{
	// IPv4 (RFC 6890 special-purpose registry).
	mustBlock("0.0.0.0/8", "this network / unspecified", false),
	mustBlock("10.0.0.0/8", "private (RFC 1918)", true),
	mustBlock("100.64.0.0/10", "shared address space / CGNAT (RFC 6598)", true),
	mustBlock("127.0.0.0/8", "loopback", true),
	mustBlock("169.254.0.0/16", "link-local / cloud metadata", false),
	mustBlock("172.16.0.0/12", "private (RFC 1918)", true),
	mustBlock("192.0.0.0/24", "IETF protocol assignments", false),
	mustBlock("192.0.2.0/24", "documentation (TEST-NET-1)", false),
	mustBlock("192.88.99.0/24", "6to4 relay anycast", false),
	mustBlock("192.168.0.0/16", "private (RFC 1918)", true),
	mustBlock("198.18.0.0/15", "benchmarking", false),
	mustBlock("198.51.100.0/24", "documentation (TEST-NET-2)", false),
	mustBlock("203.0.113.0/24", "documentation (TEST-NET-3)", false),
	mustBlock("224.0.0.0/4", "multicast", false),
	mustBlock("240.0.0.0/4", "reserved / broadcast", false),
	// IPv6 (RFC 6890, RFC 4291).
	mustBlock("::/128", "unspecified", false),
	mustBlock("::1/128", "loopback", true),
	mustBlock("::/96", "IPv4-compatible (deprecated)", false),
	mustBlock("64:ff9b::/96", "NAT64 (embeds IPv4)", false),
	mustBlock("64:ff9b:1::/48", "local-use NAT64", false),
	mustBlock("100::/64", "discard-only", false),
	mustBlock("2001::/32", "Teredo (embeds IPv4)", false),
	mustBlock("2001:2::/48", "benchmarking", false),
	mustBlock("2001:10::/28", "ORCHID", false),
	mustBlock("2001:20::/28", "ORCHIDv2", false),
	mustBlock("2001:db8::/32", "documentation", false),
	mustBlock("2002::/16", "6to4 (embeds IPv4)", false),
	mustBlock("3fff::/20", "documentation", false),
	mustBlock("5f00::/16", "segment routing SIDs", false),
	mustBlock("fc00::/7", "unique local", true),
	mustBlock("fe80::/10", "link-local", false),
	mustBlock("fec0::/10", "site-local (deprecated)", false),
	mustBlock("ff00::/8", "multicast", false),
}

// Policy decides which addresses are allowed. The zero value is the
// production policy: public unicast only.
type Policy struct {
	// AllowPrivate also permits loopback, RFC 1918, CGNAT and unique-local
	// addresses, for local development against a receiver on the same
	// machine or network. Link-local (cloud metadata), unspecified,
	// multicast and reserved ranges stay blocked. Never enable it in
	// production.
	AllowPrivate bool
}

// Check returns nil when p allows a, otherwise a *BlockedError.
func (p Policy) Check(addr netip.Addr) error {
	if !addr.IsValid() {
		return &BlockedError{Addr: addr, Range: "invalid address"}
	}
	addr = addr.WithZone("")
	if addr.Is4In6() {
		addr = addr.Unmap()
	}
	for _, b := range blocked {
		if b.prefix.Contains(addr) {
			if p.AllowPrivate && b.dev {
				return nil
			}
			return &BlockedError{Addr: addr, Range: b.name}
		}
	}
	return nil
}

// CheckAll returns nil when p allows every address in addrs (at least one).
func (p Policy) CheckAll(addrs []netip.Addr) error {
	if len(addrs) == 0 {
		return &BlockedError{Range: "no addresses"}
	}
	for _, a := range addrs {
		if err := p.Check(a); err != nil {
			return err
		}
	}
	return nil
}

// Control is a net.Dialer Control function: it runs after name resolution,
// for every address the dialer is about to connect to, and refuses the
// connection unless p allows the address.
func (p Policy) Control(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return &BlockedError{Range: "unparsable dial address"}
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return &BlockedError{Range: "dial address is not an IP"}
	}
	return p.Check(a)
}
