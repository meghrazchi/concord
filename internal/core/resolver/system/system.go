// Package system is the ports.Resolver driver over the Go DNS resolver
// (CONCORD_RESOLVER_DRIVER=system). Every lookup runs under a timeout;
// NXDOMAIN and empty answers map to model.ErrNotFound and every other failure
// (timeouts, SERVFAIL, refused, network errors) to model.ErrUnavailable, so
// callers can tell "the record is not there" from "try again later".
//
// In production the resolver points at the node-local validating Unbound
// (docs/DNS.md §3) through Config.Server.
package system

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the driver name used in CONCORD_RESOLVER_DRIVER.
const Name = "system"

// DefaultTimeout bounds one lookup when Config.Timeout is zero.
const DefaultTimeout = 5 * time.Second

const maxNameLen = 253

// Config configures the resolver.
type Config struct {
	// Timeout bounds every lookup (DefaultTimeout when zero).
	Timeout time.Duration
	// Server, when set, is the host:port of the DNS server to query instead
	// of the system configuration (for example the node-local Unbound).
	Server string
}

// Resolver implements ports.Resolver. It is safe for concurrent use.
type Resolver struct {
	r       *net.Resolver
	timeout time.Duration
}

var (
	_ ports.Resolver           = (*Resolver)(nil)
	_ ports.HostResolver       = (*Resolver)(nil)
	_ ports.NameserverResolver = (*Resolver)(nil)
)

// New returns a resolver configured by cfg.
func New(cfg Config) *Resolver {
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	r := &net.Resolver{PreferGo: true}
	if cfg.Server != "" {
		server := cfg.Server
		r.Dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, server)
		}
	}
	return &Resolver{r: r, timeout: cfg.Timeout}
}

func fqdn(name string) (string, error) {
	name = strings.TrimSuffix(strings.TrimSpace(name), ".")
	if name == "" || len(name) > maxNameLen || strings.ContainsAny(name, " \t\r\n\x00") {
		return "", model.Invalid("name", "must be a DNS name of at most 253 characters")
	}
	return name + ".", nil
}

func (r *Resolver) mapErr(ctx context.Context, err error) error {
	if cerr := ctx.Err(); cerr != nil && !errors.Is(cerr, context.DeadlineExceeded) {
		return fmt.Errorf("resolver: %w", cerr)
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return model.ErrNotFound
	}
	if errors.As(err, &dnsErr) && (dnsErr.IsTimeout || dnsErr.IsTemporary) {
		return fmt.Errorf("resolver: temporary failure: %w", model.ErrUnavailable)
	}
	return fmt.Errorf("resolver: lookup failed: %w", model.ErrUnavailable)
}

// LookupTXT implements ports.Resolver.
func (r *Resolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	q, err := fqdn(name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	txt, err := r.r.LookupTXT(ctx, q)
	if err != nil {
		return nil, r.mapErr(ctx, err)
	}
	if len(txt) == 0 {
		return nil, model.ErrNotFound
	}
	return txt, nil
}

// LookupMX implements ports.Resolver.
func (r *Resolver) LookupMX(ctx context.Context, name string) ([]model.MX, error) {
	q, err := fqdn(name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	records, err := r.r.LookupMX(ctx, q)
	if err != nil && len(records) == 0 {
		return nil, r.mapErr(ctx, err)
	}
	out := make([]model.MX, 0, len(records))
	for _, rec := range records {
		out = append(out, model.MX{Host: strings.TrimSuffix(rec.Host, "."), Preference: rec.Pref})
	}
	if len(out) == 0 {
		return nil, model.ErrNotFound
	}
	slices.SortStableFunc(out, func(a, b model.MX) int { return int(a.Preference) - int(b.Preference) })
	return out, nil
}

// LookupCNAME implements ports.Resolver. A name without a CNAME record is
// model.ErrNotFound (the Go resolver would return the name itself). The Go
// resolver follows the whole chain, so the result is the final canonical
// name, not the first hop; domain verification therefore also accepts a
// record whose chain ends where the platform target's chain ends.
func (r *Resolver) LookupCNAME(ctx context.Context, name string) (string, error) {
	q, err := fqdn(name)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	target, err := r.r.LookupCNAME(ctx, q)
	if err != nil {
		return "", r.mapErr(ctx, err)
	}
	if strings.EqualFold(target, q) || target == "" {
		return "", model.ErrNotFound
	}
	return strings.TrimSuffix(target, "."), nil
}

// LookupSRV implements ports.Resolver. The name is looked up as given (an
// empty service and protocol make the Go resolver query it as is), so a
// record whose target is "." (service not offered) is returned as that.
func (r *Resolver) LookupSRV(ctx context.Context, name string) ([]model.SRV, error) {
	q, err := fqdn(name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	_, records, err := r.r.LookupSRV(ctx, "", "", q)
	if err != nil && len(records) == 0 {
		return nil, r.mapErr(ctx, err)
	}
	out := make([]model.SRV, 0, len(records))
	for _, rec := range records {
		out = append(out, model.SRV{Target: model.NormalizeSRVTarget(rec.Target), Priority: rec.Priority, Weight: rec.Weight, Port: rec.Port})
	}
	if len(out) == 0 {
		return nil, model.ErrNotFound
	}
	slices.SortStableFunc(out, func(a, b model.SRV) int { return int(a.Priority) - int(b.Priority) })
	return out, nil
}

// LookupIP implements ports.HostResolver: the IPv4 and IPv6 addresses of
// host, unmapped (an IPv4-mapped IPv6 answer becomes IPv4).
func (r *Resolver) LookupIP(ctx context.Context, host string) ([]netip.Addr, error) {
	q, err := fqdn(host)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	addrs, err := r.r.LookupNetIP(ctx, "ip", q)
	if err != nil {
		return nil, r.mapErr(ctx, err)
	}
	if len(addrs) == 0 {
		return nil, model.ErrNotFound
	}
	for i := range addrs {
		addrs[i] = addrs[i].Unmap()
	}
	return addrs, nil
}

// LookupNS implements ports.NameserverResolver: the NS host names published
// at name, without trailing dot. A name that is not a zone apex is
// model.ErrNotFound.
func (r *Resolver) LookupNS(ctx context.Context, name string) ([]string, error) {
	q, err := fqdn(name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	records, err := r.r.LookupNS(ctx, q)
	if err != nil && len(records) == 0 {
		return nil, r.mapErr(ctx, err)
	}
	out := make([]string, 0, len(records))
	for _, rec := range records {
		out = append(out, strings.TrimSuffix(rec.Host, "."))
	}
	if len(out) == 0 {
		return nil, model.ErrNotFound
	}
	return out, nil
}
