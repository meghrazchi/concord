// Package authoritative is the ports.Resolver driver that answers from the
// zone's own authoritative nameservers instead of a cache
// (CONCORD_DNS_VERIFY_MODE=authoritative, docs/DNS.md "Authoritative
// verification"). A record a customer just fixed shows up immediately, and a
// nameserver that is stale or out of sync is detected.
//
// For each name the driver finds the zone cut (walking up from the name, it
// asks the configured recursive resolver for NS records), resolves every NS
// host, queries each nameserver directly (RD=0, EDNS0, UDP with a TCP
// fallback on truncation), follows CNAMEs into whatever zone the target
// lives in, and compares the answers:
//
//   - all nameservers that answered agree: that answer;
//   - they disagree: *model.InconsistentError naming the servers that differ;
//   - some failed and at least one answered: the answers of those that did
//     (a partial result, counted);
//   - all failed: model.ErrUnavailable, never model.ErrNotFound.
//
// Domain names are customer input, so every lookup is bounded (query budget,
// per-query timeout, CNAME chain, nameservers per zone, response size) and
// nameserver addresses are checked with internal/platform/netguard before
// and while connecting.
package authoritative

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/miekg/dns"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/netguard"
)

// Defaults of the bounds in Config.
const (
	DefaultQueryTimeout   = 3 * time.Second
	DefaultLookupTimeout  = 15 * time.Second
	DefaultMaxQueries     = 100
	DefaultMaxCNAMEChain  = 8
	DefaultMaxNameservers = 8
)

const (
	maxNameLength  = 253
	maxLabelLength = 63
	// maxTXTValueBytes bounds one TXT record after its strings are joined.
	maxTXTValueBytes = 8 << 10
)

// Recursive is what the driver needs from the configured recursive resolver
// (Unbound): NS records to find the zone cut and host addresses of the
// nameservers. internal/core/resolver/system implements it.
type Recursive interface {
	ports.NameserverResolver
	ports.HostResolver
}

// Config configures the resolver. Recursive is required.
type Config struct {
	// Recursive finds nameservers and their addresses.
	Recursive Recursive
	// Policy decides which nameserver addresses may be queried. The zero
	// value allows public unicast addresses only; tests that run servers on
	// loopback set AllowPrivate.
	Policy netguard.Policy
	// QueryTimeout bounds one query to one nameserver (DefaultQueryTimeout
	// when zero).
	QueryTimeout time.Duration
	// LookupTimeout bounds one whole lookup (DefaultLookupTimeout when
	// zero); the deadline of the caller's context applies as well.
	LookupTimeout time.Duration
	// MaxQueries is the query budget of one lookup: every recursive
	// resolver call and every nameserver query (including a TCP retry)
	// spends one (DefaultMaxQueries when zero).
	MaxQueries int
	// MaxCNAMEChain bounds the CNAMEs followed for one lookup
	// (DefaultMaxCNAMEChain when zero).
	MaxCNAMEChain int
	// MaxNameservers bounds the nameservers queried per zone; extra ones
	// are ignored (DefaultMaxNameservers when zero).
	MaxNameservers int
	// Meter records the driver's metrics; nil records nothing.
	Meter metric.Meter
}

// Resolver implements ports.Resolver, ports.HostResolver and
// ports.NameserverResolver. Host and NS lookups pass through to the
// recursive resolver: only the record lookups are authoritative. It is safe
// for concurrent use.
type Resolver struct {
	recursive Recursive
	policy    netguard.Policy
	limits    limits
	metrics   *metrics
	// endpoint returns the address to dial for a nameserver; the port is 53
	// except in tests, which run servers on ephemeral ports.
	endpoint func(host string, addr netip.Addr) string
}

type limits struct {
	queryTimeout   time.Duration
	lookupTimeout  time.Duration
	maxQueries     int
	maxCNAMEChain  int
	maxNameservers int
}

var (
	_ ports.Resolver           = (*Resolver)(nil)
	_ ports.HostResolver       = (*Resolver)(nil)
	_ ports.NameserverResolver = (*Resolver)(nil)
)

// New returns a resolver configured by cfg.
func New(cfg Config) (*Resolver, error) {
	if cfg.Recursive == nil {
		return nil, errors.New("authoritative: a recursive resolver is required")
	}
	instruments, err := newMetrics(cfg.Meter)
	if err != nil {
		return nil, err
	}
	return &Resolver{
		recursive: cfg.Recursive,
		policy:    cfg.Policy,
		limits: limits{
			queryTimeout:   positiveOr(cfg.QueryTimeout, DefaultQueryTimeout),
			lookupTimeout:  positiveOr(cfg.LookupTimeout, DefaultLookupTimeout),
			maxQueries:     positiveOr(cfg.MaxQueries, DefaultMaxQueries),
			maxCNAMEChain:  positiveOr(cfg.MaxCNAMEChain, DefaultMaxCNAMEChain),
			maxNameservers: positiveOr(cfg.MaxNameservers, DefaultMaxNameservers),
		},
		metrics:  instruments,
		endpoint: func(_ string, addr netip.Addr) string { return netip.AddrPortFrom(addr, 53).String() },
	}, nil
}

func positiveOr[T ~int | ~int64](v, fallback T) T {
	if v <= 0 {
		return fallback
	}
	return v
}

// LookupIP implements ports.HostResolver through the recursive resolver.
func (r *Resolver) LookupIP(ctx context.Context, host string) ([]netip.Addr, error) {
	addrs, err := r.recursive.LookupIP(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("authoritative: %w", err)
	}
	return addrs, nil
}

// LookupNS implements ports.NameserverResolver through the recursive
// resolver.
func (r *Resolver) LookupNS(ctx context.Context, name string) ([]string, error) {
	hosts, err := r.recursive.LookupNS(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("authoritative: %w", err)
	}
	return hosts, nil
}

// LookupTXT implements ports.Resolver: the TXT records at name (following
// CNAMEs), each record's strings joined, sorted.
func (r *Resolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	records, err := r.lookup(ctx, name, dns.TypeTXT)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(records))
	for _, rr := range records {
		if txt, ok := rr.(*dns.TXT); ok {
			if value := strings.Join(txt.Txt, ""); len(value) <= maxTXTValueBytes {
				out = append(out, value)
			}
		}
	}
	slices.Sort(out)
	if len(out) == 0 {
		return nil, model.ErrNotFound
	}
	return out, nil
}

// LookupMX implements ports.Resolver: the MX records at name sorted by
// preference.
func (r *Resolver) LookupMX(ctx context.Context, name string) ([]model.MX, error) {
	records, err := r.lookup(ctx, name, dns.TypeMX)
	if err != nil {
		return nil, err
	}
	out := make([]model.MX, 0, len(records))
	for _, rr := range records {
		if mx, ok := rr.(*dns.MX); ok {
			out = append(out, model.MX{Host: trimDot(strings.ToLower(mx.Mx)), Preference: mx.Preference})
		}
	}
	slices.SortStableFunc(out, func(a, b model.MX) int {
		return cmpPriority(int(a.Preference), int(b.Preference), a.Host, b.Host)
	})
	if len(out) == 0 {
		return nil, model.ErrNotFound
	}
	return out, nil
}

// LookupCNAME implements ports.Resolver: the target of the CNAME at name
// (the first hop, not the end of the chain), model.ErrNotFound when name has
// none.
func (r *Resolver) LookupCNAME(ctx context.Context, name string) (string, error) {
	records, err := r.lookup(ctx, name, dns.TypeCNAME)
	if err != nil {
		return "", err
	}
	for _, rr := range records {
		if cname, ok := rr.(*dns.CNAME); ok {
			return trimDot(strings.ToLower(cname.Target)), nil
		}
	}
	return "", model.ErrNotFound
}

// LookupSRV implements ports.Resolver: the SRV records at name sorted by
// priority.
func (r *Resolver) LookupSRV(ctx context.Context, name string) ([]model.SRV, error) {
	records, err := r.lookup(ctx, name, dns.TypeSRV)
	if err != nil {
		return nil, err
	}
	out := make([]model.SRV, 0, len(records))
	for _, rr := range records {
		if srv, ok := rr.(*dns.SRV); ok {
			out = append(out, model.SRV{Target: model.NormalizeSRVTarget(srv.Target), Priority: srv.Priority, Weight: srv.Weight, Port: srv.Port})
		}
	}
	slices.SortStableFunc(out, func(a, b model.SRV) int {
		return cmpPriority(int(a.Priority), int(b.Priority), a.Target, b.Target)
	})
	if len(out) == 0 {
		return nil, model.ErrNotFound
	}
	return out, nil
}

func cmpPriority(a, b int, hostA, hostB string) int {
	if a != b {
		return a - b
	}
	return strings.Compare(hostA, hostB)
}

func trimDot(name string) string { return strings.TrimSuffix(name, ".") }

// queryName validates a customer-supplied name and returns its lower-case
// fully qualified form.
func queryName(name string) (string, error) {
	name = strings.TrimSpace(name)
	name = strings.TrimSuffix(name, ".")
	if name == "" || len(name) > maxNameLength {
		return "", model.Invalid("name", "must be a DNS name of at most 253 characters")
	}
	for _, label := range strings.Split(name, ".") {
		if label == "" || len(label) > maxLabelLength {
			return "", model.Invalid("name", "must be a DNS name with labels of 1 to 63 characters")
		}
	}
	if !isHostnameCharacters(name) {
		return "", model.Invalid("name", "must contain only letters, digits, hyphens, underscores and dots (internationalized names in punycode)")
	}
	return strings.ToLower(name) + ".", nil
}

// isHostnameCharacters reports whether name is ASCII letters, digits, hyphen,
// underscore (service labels such as _dmarc) and dots: the form names have on
// the wire, so lower-casing never changes the length.
func isHostnameCharacters(name string) bool {
	for i := range len(name) {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.':
		default:
			return false
		}
	}
	return true
}

// lookup resolves name for qtype and returns the records at the end of the
// CNAME chain (the CNAME records themselves for qtype CNAME).
func (r *Resolver) lookup(ctx context.Context, name string, qtype uint16) ([]dns.RR, error) {
	fqdn, err := queryName(name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, r.limits.lookupTimeout)
	defer cancel()
	run := newRun(r)
	records, err := run.resolve(ctx, fqdn, qtype)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil && !errors.Is(cerr, context.DeadlineExceeded) {
			return nil, fmt.Errorf("authoritative: %w", cerr)
		}
		return nil, err
	}
	return records, nil
}
