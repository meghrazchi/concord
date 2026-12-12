package authoritative

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/netguard"
)

// fakeNS is an in-process authoritative nameserver on loopback (UDP and TCP
// on one port) serving a fixed zone, with switches for the misbehavior the
// resolver must survive.
type fakeNS struct {
	host string
	port int
	zone map[string][]dns.RR

	// Behavior switches, set before the server starts.
	drop          bool // never answers
	truncateUDP   bool // answers over UDP with TC=1 and no data
	wrongID       bool // answers with a different message ID
	wrongQuestion bool // answers a different question
	strayFirst    bool // sends a wrong-ID datagram before the real answer
	rcode         int  // answers with this rcode instead of data
	notAuthority  bool // answers without the AA flag
	noChase       bool // does not follow in-zone CNAMEs inside one answer
	manyRecords   bool // answers with more records than the bound allows

	udpHits, tcpHits atomic.Int32
	lastRequest      atomic.Pointer[dns.Msg]
}

func (f *fakeNS) hits() int { return int(f.udpHits.Load() + f.tcpHits.Load()) }

// startNS runs a nameserver for the records (zone-file lines) and stops it
// when the test ends.
func startNS(t *testing.T, host string, configure func(*fakeNS), lines ...string) *fakeNS {
	t.Helper()
	server := &fakeNS{host: host, zone: map[string][]dns.RR{}}
	for _, line := range lines {
		rr, err := dns.NewRR(line)
		require.NoError(t, err, line)
		owner := dns.CanonicalName(rr.Header().Name)
		server.zone[owner] = append(server.zone[owner], rr)
	}
	if configure != nil {
		configure(server)
	}
	packetConn, listener := listenUDPAndTCP(t)
	server.port = packetConn.LocalAddr().(*net.UDPAddr).Port
	var started sync.WaitGroup
	started.Add(2)
	servers := []*dns.Server{
		{PacketConn: packetConn, Handler: server, NotifyStartedFunc: started.Done},
		{Listener: listener, Handler: server, NotifyStartedFunc: started.Done},
	}
	for _, s := range servers {
		go func() { _ = s.ActivateAndServe() }()
	}
	started.Wait()
	t.Cleanup(func() {
		for _, s := range servers {
			_ = s.Shutdown()
		}
	})
	return server
}

// ServeDNS implements dns.Handler.
func (f *fakeNS) ServeDNS(writer dns.ResponseWriter, req *dns.Msg) {
	overUDP := writer.RemoteAddr().Network() == "udp"
	if overUDP {
		f.udpHits.Add(1)
	} else {
		f.tcpHits.Add(1)
	}
	f.lastRequest.Store(req.Copy())
	if f.drop {
		return
	}
	resp := new(dns.Msg)
	resp.SetReply(req)
	resp.Authoritative = !f.notAuthority
	if req.IsEdns0() != nil {
		resp.SetEdns0(ednsBufferSize, false)
	}
	switch {
	case f.rcode != 0:
		resp.Rcode = f.rcode
	case f.truncateUDP && overUDP:
		resp.Truncated = true
	default:
		f.fill(resp, req.Question[0])
	}
	if f.wrongQuestion {
		resp.Question = []dns.Question{{Name: "other.test.", Qtype: req.Question[0].Qtype, Qclass: dns.ClassINET}}
	}
	if f.strayFirst && overUDP {
		stray := resp.Copy()
		stray.Id++
		_ = writer.WriteMsg(stray)
	}
	if f.wrongID {
		resp.Id++
	}
	_ = writer.WriteMsg(resp)
}

func (f *fakeNS) fill(resp *dns.Msg, question dns.Question) {
	if f.manyRecords {
		for i := range maxRecordsPerSection + 1 {
			resp.Answer = append(resp.Answer, &dns.TXT{Hdr: dns.RR_Header{Name: question.Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET}, Txt: []string{"r" + strconv.Itoa(i)}})
		}
		return
	}
	name := dns.CanonicalName(question.Name)
	if _, exists := f.zone[name]; !exists {
		resp.Rcode = dns.RcodeNameError
		return
	}
	for range 16 {
		var direct, cnames []dns.RR
		for _, rr := range f.zone[name] {
			switch rr.Header().Rrtype {
			case question.Qtype:
				direct = append(direct, rr)
			case dns.TypeCNAME:
				cnames = append(cnames, rr)
			}
		}
		if len(direct) > 0 {
			resp.Answer = append(resp.Answer, direct...)
			return
		}
		if len(cnames) == 0 {
			return
		}
		resp.Answer = append(resp.Answer, cnames...)
		target := dns.CanonicalName(cnames[0].(*dns.CNAME).Target)
		if _, inZone := f.zone[target]; f.noChase || !inZone {
			return
		}
		name = target
	}
}

// fakeRecursive is the recursive resolver: NS records per zone apex and
// addresses per host, all on loopback.
type fakeRecursive struct {
	mu      sync.Mutex
	ns      map[string][]string
	ips     map[string][]netip.Addr
	ports   map[string]int
	errs    map[string]error
	nsCalls atomic.Int32
	ipCalls atomic.Int32
}

func newFakeRecursive() *fakeRecursive {
	return &fakeRecursive{ns: map[string][]string{}, ips: map[string][]netip.Addr{}, ports: map[string]int{}, errs: map[string]error{}}
}

// addZone delegates apex to the servers.
func (f *fakeRecursive) addZone(apex string, servers ...*fakeNS) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range servers {
		f.ns[apex] = append(f.ns[apex], s.host+".")
		f.ips[s.host] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
		f.ports[s.host] = s.port
	}
}

func (f *fakeRecursive) LookupNS(_ context.Context, name string) ([]string, error) {
	f.nsCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.errs["ns:"+name]; err != nil {
		return nil, err
	}
	if hosts, ok := f.ns[name]; ok {
		return hosts, nil
	}
	return nil, model.ErrNotFound
}

func (f *fakeRecursive) LookupIP(_ context.Context, host string) ([]netip.Addr, error) {
	f.ipCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.errs["ip:"+host]; err != nil {
		return nil, err
	}
	if ips, ok := f.ips[host]; ok {
		return ips, nil
	}
	return nil, model.ErrNotFound
}

// testEnv is a resolver wired to a fake recursive resolver and a metrics
// reader.
type testEnv struct {
	resolver  *Resolver
	recursive *fakeRecursive
	reader    *sdkmetric.ManualReader
}

// newEnv returns an environment that may query loopback; tweak edits the
// config before the resolver is built.
func newEnv(t *testing.T, tweak func(*Config)) *testEnv {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	recursive := newFakeRecursive()
	cfg := Config{
		Recursive:    recursive,
		Policy:       netguard.Policy{AllowPrivate: true},
		QueryTimeout: 200 * time.Millisecond,
		Meter:        sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"),
	}
	if tweak != nil {
		tweak(&cfg)
	}
	r, err := New(cfg)
	require.NoError(t, err)
	r.endpoint = func(host string, addr netip.Addr) string {
		recursive.mu.Lock()
		defer recursive.mu.Unlock()
		return net.JoinHostPort(addr.String(), strconv.Itoa(recursive.ports[host]))
	}
	return &testEnv{resolver: r, recursive: recursive, reader: reader}
}

// count sums a counter over its data points whose attributes match key=value
// (every point when key is empty).
func (e *testEnv) count(t *testing.T, name, key, value string) int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, e.reader.Collect(t.Context(), &collected))
	var total int64
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if m.Name != name || !ok {
				continue
			}
			for _, point := range sum.DataPoints {
				if v, found := point.Attributes.Value(attribute.Key(key)); key == "" || (found && v.AsString() == value) {
					total += point.Value
				}
			}
		}
	}
	return total
}

// listenUDPAndTCP opens a UDP socket and a TCP listener on the same free
// loopback port. Another test may take the TCP side of a port that was free
// for UDP, so it tries again.
func listenUDPAndTCP(t *testing.T) (net.PacketConn, net.Listener) {
	t.Helper()
	var listen net.ListenConfig
	for range 50 {
		packetConn, err := listen.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
		require.NoError(t, err)
		port := packetConn.LocalAddr().(*net.UDPAddr).Port
		listener, err := listen.Listen(t.Context(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			return packetConn, listener
		}
		_ = packetConn.Close()
	}
	require.FailNow(t, "no loopback port free for both UDP and TCP")
	return nil, nil
}
