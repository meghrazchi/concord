// Package dnsbl checks IP addresses against DNS blocklists (DNSBLs) such as
// Spamhaus ZEN, Barracuda and SpamCop (docs/DELIVERABILITY.md §4.3).
//
// A DNSBL is queried by looking up the address's reversed form under the
// list's zone: 192.0.2.10 on zen.spamhaus.org is
// 10.2.0.192.zen.spamhaus.org; an IPv6 address uses its 32 reversed
// nibbles. NXDOMAIN means the address is not listed; an A record in
// 127.0.0.0/8 means it is. Lists also answer with codes that mean the
// query itself was refused (Spamhaus 127.255.255.252/254/255: a malformed
// query, a public or cloud resolver, or a rate limit or invalid DQS key).
// Those, any other lookup failure, and answers outside 127.0.0.0/8 (a
// resolver that rewrites NXDOMAIN) are reported as StatusError, never as
// clean: a check that could not run fails closed.
//
// The Spamhaus Data Query Service key is part of the query zone
// (<key>.zen.dq.spamhaus.net). It appears only in Zone.Name, which is used
// for the lookup and nowhere else: results, errors and labels carry
// Zone.Label, and lookup error text is redacted.
package dnsbl

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

// DefaultZones is the default zone specification: Spamhaus ZEN, Barracuda
// and SpamCop.
const DefaultZones = "spamhaus,barracuda,spamcop"

// Zone aliases accepted by ParseZones.
const (
	// AliasSpamhaus is Spamhaus ZEN: the DQS zone with a key, else the
	// public mirror (which refuses public and cloud resolvers).
	AliasSpamhaus = "spamhaus"
	// AliasBarracuda is the Barracuda Reputation Block List.
	AliasBarracuda = "barracuda"
	// AliasSpamCop is the SpamCop Blocking List.
	AliasSpamCop = "spamcop"
)

// Public zones of the aliases.
const (
	SpamhausPublicZone = "zen.spamhaus.org"
	spamhausDQSSuffix  = "zen.dq.spamhaus.net"
	BarracudaZone      = "b.barracudacentral.org"
	SpamCopZone        = "bl.spamcop.net"
)

// DefaultTimeout bounds one lookup.
const DefaultTimeout = 5 * time.Second

// DefaultConcurrency bounds the lookups in flight in CheckAll.
const DefaultConcurrency = 8

// maxZones bounds a zone specification.
const maxZones = 32

// Resolver looks up the A records of a name. *net.Resolver satisfies it.
type Resolver interface {
	LookupHost(ctx context.Context, host string) ([]string, error)
}

// Zone is one blocklist.
type Zone struct {
	// Name is the query zone. It may contain a secret (the Spamhaus DQS
	// key) and is never printed.
	Name string
	// Label names the list in results, reports and metric labels (no
	// secret), for example "zen.spamhaus.org".
	Label string
	// Spamhaus marks a Spamhaus zone, whose 127.255.255.x answers are
	// refusals.
	Spamhaus bool
}

// Status is the outcome of one check.
type Status string

// Statuses.
const (
	// StatusClean: the list does not list the address (NXDOMAIN).
	StatusClean Status = "clean"
	// StatusListed: the list lists the address.
	StatusListed Status = "listed"
	// StatusError: the check could not be made (lookup failure, refusal,
	// unexpected answer). Treat it as a failed check, never as clean.
	StatusError Status = "error"
)

// Result is the outcome of checking one address on one list.
type Result struct {
	// IP is the address checked.
	IP netip.Addr
	// Zone is the list's label (Zone.Label).
	Zone string
	// Status is the outcome.
	Status Status
	// Codes are the A records answered (the listing or refusal codes),
	// sorted.
	Codes []netip.Addr
	// Detail explains a listing or an error in one sentence (no secret).
	Detail string
}

// ParseZones parses a comma-separated zone specification: the aliases
// spamhaus, barracuda and spamcop, or literal zone names. spamhaus uses the
// Data Query Service zone <key>.zen.dq.spamhaus.net when spamhausDQSKey is
// set and the public mirror zen.spamhaus.org otherwise. Duplicates are
// removed. Errors name the offending entry, never the key.
func ParseZones(spec, spamhausDQSKey string) ([]Zone, error) {
	key := strings.TrimSpace(spamhausDQSKey)
	if key != "" && !validLabel(strings.ToLower(key)) {
		return nil, errors.New("dnsbl: the Spamhaus DQS key must be a single DNS label (letters and digits)")
	}
	var out []Zone
	seen := map[string]bool{}
	for raw := range strings.SplitSeq(spec, ",") {
		name := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
		if name == "" {
			continue
		}
		z, err := zoneFor(name, strings.ToLower(key))
		if err != nil {
			return nil, err
		}
		if seen[z.Label] {
			continue
		}
		seen[z.Label] = true
		out = append(out, z)
	}
	if len(out) == 0 {
		return nil, errors.New("dnsbl: no zones configured")
	}
	if len(out) > maxZones {
		return nil, fmt.Errorf("dnsbl: at most %d zones", maxZones)
	}
	return out, nil
}

func zoneFor(name, key string) (Zone, error) {
	switch name {
	case AliasSpamhaus:
		if key != "" {
			return Zone{Name: key + "." + spamhausDQSSuffix, Label: spamhausDQSSuffix, Spamhaus: true}, nil
		}
		return Zone{Name: SpamhausPublicZone, Label: SpamhausPublicZone, Spamhaus: true}, nil
	case AliasBarracuda:
		return Zone{Name: BarracudaZone, Label: BarracudaZone}, nil
	case AliasSpamCop:
		return Zone{Name: SpamCopZone, Label: SpamCopZone}, nil
	}
	if !validZone(name) {
		return Zone{}, fmt.Errorf("dnsbl: %q is not a zone name or a known list", name)
	}
	spamhaus := name == SpamhausPublicZone || strings.HasSuffix(name, ".spamhaus.org") || strings.HasSuffix(name, ".spamhaus.net")
	return Zone{Name: name, Label: name, Spamhaus: spamhaus}, nil
}

// validZone reports whether name is a lower-case host name with at least
// two labels.
func validZone(name string) bool {
	if len(name) > 200 {
		return false
	}
	labels := strings.Split(name, ".")
	if len(labels) < 2 {
		return false
	}
	return !slices.ContainsFunc(labels, func(l string) bool { return !validLabel(l) })
}

func validLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for _, c := range l {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// Query returns the name to look up for ip on zone: the reversed octets of
// an IPv4 address (an IPv4-mapped IPv6 address counts as IPv4) or the 32
// reversed nibbles of an IPv6 address, followed by the zone.
func Query(ip netip.Addr, zone string) string {
	ip = ip.Unmap()
	var name strings.Builder
	if ip.Is4() {
		a := ip.As4()
		for i := 3; i >= 0; i-- {
			fmt.Fprintf(&name, "%d.", a[i])
		}
	} else {
		a := ip.As16()
		const hex = "0123456789abcdef"
		for i := 15; i >= 0; i-- {
			name.WriteByte(hex[a[i]&0x0f])
			name.WriteByte('.')
			name.WriteByte(hex[a[i]>>4])
			name.WriteByte('.')
		}
	}
	name.WriteString(zone)
	return name.String()
}

// Option configures a Checker.
type Option func(*Checker)

// WithTimeout sets the per-lookup timeout (default DefaultTimeout).
func WithTimeout(d time.Duration) Option {
	return func(c *Checker) {
		if d > 0 {
			c.timeout = d
		}
	}
}

// WithConcurrency sets the lookups in flight in CheckAll (default
// DefaultConcurrency).
func WithConcurrency(n int) Option {
	return func(c *Checker) {
		if n > 0 {
			c.concurrency = n
		}
	}
}

// Checker checks addresses against a set of lists. It is safe for
// concurrent use.
type Checker struct {
	res         Resolver
	zones       []Zone
	timeout     time.Duration
	concurrency int
}

// NewChecker returns a checker over zones (ParseZones) using r.
func NewChecker(r Resolver, zones []Zone, opts ...Option) (*Checker, error) {
	if r == nil {
		return nil, errors.New("dnsbl: a resolver is required")
	}
	if len(zones) == 0 {
		return nil, errors.New("dnsbl: no zones configured")
	}
	c := &Checker{res: r, zones: slices.Clone(zones), timeout: DefaultTimeout, concurrency: DefaultConcurrency}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// Zones returns the labels of the checker's lists.
func (c *Checker) Zones() []string {
	out := make([]string, len(c.zones))
	for i, z := range c.zones {
		out[i] = z.Label
	}
	return out
}

// Check checks ip on every list, in zone order.
func (c *Checker) Check(ctx context.Context, ip netip.Addr) []Result {
	return c.CheckAll(ctx, []netip.Addr{ip})
}

// CheckAll checks every address on every list, at most the configured
// concurrency at a time. Results are ordered by address (as given), then
// zone.
func (c *Checker) CheckAll(ctx context.Context, ips []netip.Addr) []Result {
	out := make([]Result, len(ips)*len(c.zones))
	sem := make(chan struct{}, c.concurrency)
	var wg sync.WaitGroup
	for i, ip := range ips {
		for j := range c.zones {
			wg.Add(1)
			sem <- struct{}{}
			go func(k int, ip netip.Addr, z Zone) {
				defer wg.Done()
				defer func() { <-sem }()
				out[k] = c.lookup(ctx, ip, z)
			}(i*len(c.zones)+j, ip, c.zones[j])
		}
	}
	wg.Wait()
	return out
}

func (c *Checker) lookup(ctx context.Context, ip netip.Addr, zone Zone) Result {
	result := Result{IP: ip.Unmap(), Zone: zone.Label}
	if !ip.IsValid() {
		result.Status, result.Detail = StatusError, "invalid IP address"
		return result
	}
	lctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	answers, err := c.res.LookupHost(lctx, Query(ip, zone.Name))
	if err != nil {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			result.Status = StatusClean
			return result
		}
		result.Status, result.Detail = StatusError, "lookup failed: "+describe(lctx, err)
		return result
	}
	return classify(result, answers, zone.Spamhaus)
}

// describe is a lookup error without the query name (which may hold the
// DQS key).
func describe(ctx context.Context, err error) string {
	var dnsErr *net.DNSError
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || (errors.As(err, &dnsErr) && dnsErr.IsTimeout):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &dnsErr) && dnsErr.IsTemporary:
		return "temporary DNS failure (SERVFAIL or no answer from the resolver)"
	default:
		return "DNS error"
	}
}

// classify turns the answers of a listed name into a result. A listing
// code wins over refusal codes in the same answer (the address is listed);
// the refusal codes are kept in Codes and named in Detail.
func classify(result Result, answers []string, spamhaus bool) Result {
	var listed, refused, bogus []netip.Addr
	for _, a := range answers {
		addr, err := netip.ParseAddr(strings.TrimSpace(a))
		if err != nil {
			bogus = append(bogus, netip.Addr{})
			continue
		}
		addr = addr.Unmap()
		result.Codes = append(result.Codes, addr)
		switch classOf(addr, spamhaus) {
		case classListed:
			listed = append(listed, addr)
		case classRefused:
			refused = append(refused, addr)
		default:
			bogus = append(bogus, addr)
		}
	}
	slices.SortFunc(result.Codes, func(a, b netip.Addr) int { return a.Compare(b) })
	switch {
	case len(listed) > 0:
		result.Status = StatusListed
		result.Detail = "listed with code " + joinAddrs(listed)
		if len(refused)+len(bogus) > 0 {
			result.Detail += " (the answer also held non-listing codes)"
		}
	case len(refused) > 0:
		result.Status = StatusError
		result.Detail = refusalDetail(refused)
	case len(answers) == 0:
		result.Status, result.Detail = StatusError, "empty answer"
	default:
		result.Status = StatusError
		result.Detail = "unexpected answer outside 127.0.0.0/8 (a resolver that rewrites NXDOMAIN?); use a resolver that does not"
	}
	return result
}

type codeClass int

const (
	classBogus codeClass = iota
	classListed
	classRefused
)

var (
	loopback    = netip.MustParsePrefix("127.0.0.0/8")
	refusalNet  = netip.MustParsePrefix("127.255.255.0/24")
	localhostIP = netip.MustParseAddr("127.0.0.1")
)

func classOf(a netip.Addr, spamhaus bool) codeClass {
	switch {
	case !a.Is4() || !loopback.Contains(a) || a == localhostIP:
		return classBogus
	case refusalNet.Contains(a):
		return classRefused
	case spamhaus:
		// ZEN listing codes are 127.0.0.2 to 127.0.0.11.
		if o := a.As4(); o[1] == 0 && o[2] == 0 && o[3] >= 2 && o[3] <= 11 {
			return classListed
		}
		return classBogus
	default:
		return classListed
	}
}

func refusalDetail(codes []netip.Addr) string {
	switch codes[0].As4()[3] {
	case 252:
		return "query refused by the list (127.255.255.252: malformed query or typo in the zone)"
	case 254:
		return "query refused by the list (127.255.255.254: queries through public or cloud resolvers are refused; use a Spamhaus DQS key or a dedicated resolver)"
	case 255:
		return "query refused by the list (127.255.255.255: excessive queries or an invalid DQS key)"
	default:
		return "query refused by the list (" + joinAddrs(codes) + ")"
	}
}

func joinAddrs(as []netip.Addr) string {
	s := make([]string, len(as))
	for i, a := range as {
		s[i] = a.String()
	}
	slices.Sort(s)
	return strings.Join(s, ", ")
}
