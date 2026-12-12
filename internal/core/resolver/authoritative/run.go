package authoritative

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/miekg/dns"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Errors of the bounds. They wrap model.ErrUnavailable: a lookup that hit a
// bound could not be answered now, which is not the same as "missing".
var (
	errBudget       = fmt.Errorf("authoritative: query budget exhausted: %w", model.ErrUnavailable)
	errCNAMEChain   = fmt.Errorf("authoritative: CNAME chain too long: %w", model.ErrUnavailable)
	errCNAMELoop    = fmt.Errorf("authoritative: CNAME loop: %w", model.ErrUnavailable)
	errNoNameserver = fmt.Errorf("authoritative: no nameserver could be queried: %w", model.ErrUnavailable)
	errAllFailed    = fmt.Errorf("authoritative: every nameserver failed: %w", model.ErrUnavailable)
)

// run is the state of one lookup: its query budget and the nameservers
// already resolved for each zone.
type run struct {
	r         *Resolver
	budget    atomic.Int64
	overdrawn atomic.Bool

	mu      sync.Mutex
	servers map[string][]nameserver
}

func newRun(r *Resolver) *run {
	l := &run{r: r, servers: map[string][]nameserver{}}
	l.budget.Store(int64(r.limits.maxQueries))
	return l
}

// spend takes one query from the budget.
func (l *run) spend(ctx context.Context) error {
	if l.budget.Add(-1) < 0 {
		if !l.overdrawn.Swap(true) {
			l.r.metrics.limit(ctx, limitBudget)
		}
		return errBudget
	}
	return nil
}

// resolve returns the records of qtype at name, following CNAMEs into the
// zones their targets live in.
func (l *run) resolve(ctx context.Context, name string, qtype uint16) ([]dns.RR, error) {
	seen := map[string]bool{}
	for hops := 0; ; hops++ {
		if hops > l.r.limits.maxCNAMEChain {
			l.r.metrics.limit(ctx, limitCNAMEChain)
			return nil, errCNAMEChain
		}
		if seen[name] {
			l.r.metrics.limit(ctx, limitCNAMELoop)
			return nil, errCNAMELoop
		}
		seen[name] = true
		ans, err := l.askZone(ctx, name, qtype)
		if err != nil {
			return nil, err
		}
		switch {
		case ans.absent:
			return nil, model.ErrNotFound
		case ans.continueAt != "":
			name = ans.continueAt
		default:
			return ans.records, nil
		}
	}
}

// askZone finds the nameservers of the zone that holds name, asks each of
// them and returns the answer they agree on.
func (l *run) askZone(ctx context.Context, name string, qtype uint16) (*answer, error) {
	servers, err := l.zoneServers(ctx, name)
	if err != nil {
		return nil, err
	}
	results := make([]serverResult, len(servers))
	var wg sync.WaitGroup
	for i := range servers {
		results[i].host = servers[i].host
		if servers[i].err != nil {
			results[i].err = servers[i].err
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i].ans, results[i].err = l.query(ctx, servers[i], name, qtype)
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("authoritative: %w: %w", err, model.ErrUnavailable)
	}
	ans, partial, err := consensus(results)
	switch {
	case err == nil:
		if partial {
			l.r.metrics.partial.Add(ctx, 1)
		}
		return ans, nil
	case errors.Is(err, model.ErrInconsistent):
		l.r.metrics.inconsistent.Add(ctx, 1)
	case !errors.Is(err, errBudget):
		l.r.metrics.allFailed.Add(ctx, 1)
	}
	return nil, err
}

// nameserver is one authoritative server of a zone: its host name and the
// address to query, or the reason it cannot be queried.
type nameserver struct {
	host string
	addr netip.Addr
	err  error
}

// zoneServers finds the zone cut of name (the nearest ancestor with NS
// records, asked of the recursive resolver) and resolves its nameservers.
func (l *run) zoneServers(ctx context.Context, name string) ([]nameserver, error) {
	zone, hosts, err := l.zoneCut(ctx, name)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	cached, ok := l.servers[zone]
	l.mu.Unlock()
	if ok {
		return cached, nil
	}
	hosts = canonicalHosts(hosts)
	if len(hosts) > l.r.limits.maxNameservers {
		l.r.metrics.limit(ctx, limitNameservers)
		hosts = hosts[:l.r.limits.maxNameservers]
	}
	servers := make([]nameserver, 0, len(hosts))
	usable := 0
	for _, host := range hosts {
		server := l.resolveServer(ctx, host)
		if server.err == nil {
			usable++
		}
		servers = append(servers, server)
	}
	if usable == 0 {
		return nil, l.noUsableServers(servers)
	}
	l.mu.Lock()
	l.servers[zone] = servers
	l.mu.Unlock()
	return servers, nil
}

// noUsableServers is the error of a zone none of whose nameservers can be
// queried; a recursive-resolver error is passed on as it is.
func (l *run) noUsableServers(servers []nameserver) error {
	for _, s := range servers {
		if errors.Is(s.err, errBudget) {
			return errBudget
		}
	}
	return errNoNameserver
}

// zoneCut walks up from name until a name has NS records.
func (l *run) zoneCut(ctx context.Context, name string) (string, []string, error) {
	for candidate := name; candidate != ""; candidate = parentName(candidate) {
		if err := l.spend(ctx); err != nil {
			return "", nil, err
		}
		hosts, err := l.r.recursive.LookupNS(ctx, candidate)
		switch {
		case err == nil && len(hosts) > 0:
			return candidate, hosts, nil
		case err == nil || errors.Is(err, model.ErrNotFound):
		default:
			return "", nil, fmt.Errorf("authoritative: find the zone's nameservers: %w", err)
		}
	}
	return "", nil, model.ErrNotFound
}

// parentName returns name without its first label ("" at the root).
func parentName(name string) string {
	_, parent, found := strings.Cut(name, ".")
	if !found || parent == "" {
		return ""
	}
	return parent
}

// canonicalHosts lower-cases, de-duplicates and sorts nameserver host names
// so the choice of servers (when there are more than the bound) is stable.
func canonicalHosts(hosts []string) []string {
	out := make([]string, 0, len(hosts))
	for _, host := range hosts {
		host = strings.ToLower(trimDot(strings.TrimSpace(host)))
		if host != "" {
			out = append(out, host)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// resolveServer resolves the address of one nameserver host and refuses
// addresses that are not public (SSRF guard). One address is queried per
// host: the first allowed IPv4 address, else the first allowed IPv6 one.
func (l *run) resolveServer(ctx context.Context, host string) nameserver {
	server := nameserver{host: host}
	if err := l.spend(ctx); err != nil {
		server.err = err
		return server
	}
	addrs, err := l.r.recursive.LookupIP(ctx, host)
	if err != nil {
		server.err = fmt.Errorf("authoritative: resolve a nameserver: %w", err)
		return server
	}
	var allowed []netip.Addr
	for _, addr := range addrs {
		if l.r.policy.Check(addr) == nil {
			allowed = append(allowed, addr.Unmap())
		}
	}
	if len(allowed) == 0 {
		l.r.metrics.queries(ctx, outcomeBlocked, 0)
		server.err = fmt.Errorf("authoritative: nameserver address is not public: %w", model.ErrUnavailable)
		return server
	}
	server.addr = allowed[0]
	for _, addr := range allowed {
		if addr.Is4() {
			server.addr = addr
			break
		}
	}
	return server
}
