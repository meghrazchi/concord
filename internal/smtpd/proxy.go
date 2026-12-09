package smtpd

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/pires/go-proxyproto"
)

// PROXY protocol (v1 and v2) on the SMTP listeners, for a load balancer that
// connects to the pods itself (Hetzner Load Balancer with "proxy protocol"
// on). Header parsing is done by github.com/pires/go-proxyproto, a maintained
// parser that bounds v1 headers to 107 bytes read in one segment, v2 headers
// to proxyproto.MaxV2HeaderSize (4 KiB) and never decodes TLVs unless asked;
// this file decides who may send a header and what the header may say.
//
// Rules (docs/SMTP.md §8, docs/THREAT_MODEL.md T39):
//   - Only a peer inside a trusted prefix is parsed, and it MUST open with a
//     valid header within the header timeout, otherwise it is closed.
//   - Any other peer is never parsed: its bytes go to the SMTP server as they
//     are, so a PROXY line from a client is an unknown command (500).
//   - LOCAL (health checks) and v1 UNKNOWN keep the socket address.
//   - PROXY over TCP/IPv4 or TCP/IPv6 sets the client address; any other
//     family (UNSPEC, UDP, Unix) or an unspecified source address is
//     rejected. TLVs are skipped unparsed.

// DefaultProxyHeaderTimeout bounds the wait for the PROXY header.
const DefaultProxyHeaderTimeout = 5 * time.Second

// proxyReadBuffer must hold a whole v1 header (107 bytes): the parser
// refuses a v1 line that is not available in one read (slow-loris defense).
const proxyReadBuffer = 256

// Results of the PROXY header handling: the "result" label of
// concord_smtp_proxy_headers_total.
const (
	proxyResultProxied  = "proxied"  // client address taken from the header
	proxyResultLocal    = "local"    // LOCAL or v1 UNKNOWN: socket address kept
	proxyResultMissing  = "missing"  // a trusted peer sent no header: closed
	proxyResultInvalid  = "invalid"  // malformed or unsupported header: closed
	proxyResultTimeout  = "timeout"  // no complete header in time: closed
	proxyResultOverload = "overload" // too many headers pending: closed
)

// errProxyHeader is wrapped by every rejected header.
var errProxyHeader = errors.New("smtpd: invalid PROXY header")

// ParseTrustedCIDRs parses CONCORD_SMTP_PROXY_TRUSTED_CIDRS entries: CIDRs
// or single addresses. A prefix covering every address (/0) is refused: it
// would let any client choose the address it is limited and locked out by.
func ParseTrustedCIDRs(entries []string) ([]netip.Prefix, error) {
	if len(entries) == 1 && strings.TrimSpace(entries[0]) == "" {
		return nil, nil // set but empty: disabled
	}
	out := make([]netip.Prefix, 0, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		var prefix netip.Prefix
		var err error
		if strings.Contains(entry, "/") {
			prefix, err = netip.ParsePrefix(entry)
		} else {
			var a netip.Addr
			if a, err = netip.ParseAddr(entry); err == nil && a.Zone() != "" {
				err = errors.New("zoned address")
			}
			prefix = netip.PrefixFrom(a, a.BitLen())
		}
		switch {
		case err != nil || !prefix.IsValid() || prefix.Addr().Zone() != "":
			return nil, fmt.Errorf("%q is not a CIDR or IP address", entry)
		case prefix.Addr().Is4In6() && prefix.Bits() < 96:
			return nil, fmt.Errorf("%q mixes IPv4-mapped and IPv6 addresses", entry)
		case prefix.Addr().Is4In6():
			// Peers are compared unmapped.
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}
		if prefix.Bits() == 0 {
			return nil, fmt.Errorf("%q trusts every address", entry)
		}
		out = append(out, prefix.Masked())
	}
	return out, nil
}

// proxyTrust is the set of peers that must send a PROXY header.
type proxyTrust []netip.Prefix

// trusts reports whether the TCP peer addr is inside a trusted prefix. Only
// TCP addresses can be trusted.
func (t proxyTrust) trusts(addr net.Addr) bool {
	ta, ok := addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	ip := ta.AddrPort().Addr().Unmap()
	for _, p := range t {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// proxySettings configure the PROXY layer of a listener; nil trust disables
// it.
type proxySettings struct {
	trust      proxyTrust
	timeout    time.Duration
	maxPending int
	result     func(result string)
}

// proxyListener reads the PROXY header of connections from trusted peers
// before they reach the connection limits, so the per-IP cap, the AUTH
// lockout and the logs see the client address. Headers are read on their
// own goroutines (at most maxPending at once, each bounded by the header
// timeout), so a slow peer never holds up the accept loop.
type proxyListener struct {
	net.Listener
	settings proxySettings

	pending chan struct{}
	conns   chan net.Conn
	errs    chan error
	closed  chan struct{}
	once    sync.Once
	wg      sync.WaitGroup

	mu      sync.Mutex
	reading map[net.Conn]struct{} // connections whose header is being read
}

func newProxyListener(l net.Listener, s proxySettings) *proxyListener {
	p := &proxyListener{
		Listener: l,
		settings: s,
		pending:  make(chan struct{}, s.maxPending),
		conns:    make(chan net.Conn),
		errs:     make(chan error),
		closed:   make(chan struct{}),
		reading:  make(map[net.Conn]struct{}),
	}
	p.wg.Go(p.run)
	return p
}

// Accept returns the next connection: a plain one from an untrusted peer, or
// one whose valid header has been read.
func (p *proxyListener) Accept() (net.Conn, error) {
	select {
	case c := <-p.conns:
		return c, nil
	case err := <-p.errs:
		return nil, err
	case <-p.closed:
		return nil, net.ErrClosed
	}
}

// Close stops accepting, closes the connections whose header is still being
// read and waits for the goroutines of the listener.
func (p *proxyListener) Close() error {
	p.once.Do(func() { close(p.closed) })
	err := p.Listener.Close()
	p.mu.Lock()
	for c := range p.reading {
		_ = c.Close() //nolint:gosec // the reader goroutine notices the closed socket
	}
	p.mu.Unlock()
	p.wg.Wait()
	return err //nolint:wrapcheck // net.Listener contract
}

func (p *proxyListener) run() {
	for {
		conn, err := p.Listener.Accept()
		if err != nil {
			// The consumer (go-smtp) decides whether to retry.
			select {
			case p.errs <- err:
			case <-p.closed:
				return
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		if !p.settings.trust.trusts(conn.RemoteAddr()) {
			p.deliver(conn)
			continue
		}
		select {
		case p.pending <- struct{}{}:
		default:
			p.settings.result(proxyResultOverload)
			_ = conn.Close() //nolint:gosec // refused: nothing else to do with it
			continue
		}
		if !p.track(conn) {
			<-p.pending
			_ = conn.Close() //nolint:gosec // the listener is closed
			return
		}
		p.wg.Go(func() {
			defer func() { <-p.pending }()
			pc, result, err := readProxyHeader(conn, p.settings.timeout)
			p.untrack(conn)
			p.settings.result(result)
			if err != nil {
				_ = conn.Close() //nolint:gosec // rejected: the peer gets no reply
				return
			}
			p.deliver(pc)
		})
	}
}

// track records c as reading its header, unless the listener is closed.
func (p *proxyListener) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.closed:
		return false
	default:
		p.reading[c] = struct{}{}
		return true
	}
}

func (p *proxyListener) untrack(c net.Conn) {
	p.mu.Lock()
	delete(p.reading, c)
	p.mu.Unlock()
}

// deliver hands c to Accept, or closes it once the listener is closed.
func (p *proxyListener) deliver(c net.Conn) {
	select {
	case p.conns <- c:
	case <-p.closed:
		_ = c.Close() //nolint:gosec // the listener is closed
	}
}

// readProxyHeader reads the mandatory PROXY header of c within timeout and
// returns the connection carrying the client address, with the result label.
func readProxyHeader(conn net.Conn, timeout time.Duration) (net.Conn, string, error) {
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, proxyResultInvalid, fmt.Errorf("smtpd: proxy header deadline: %w", err)
	}
	reader := bufio.NewReaderSize(conn, proxyReadBuffer)
	remote, result, err := parseProxyHeader(reader, conn.RemoteAddr())
	if err != nil {
		return nil, result, err
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return nil, proxyResultInvalid, fmt.Errorf("smtpd: proxy header deadline: %w", err)
	}
	pc := &proxiedConn{Conn: conn, remote: remote}
	// Bytes that followed the header (a TLS ClientHello on 465). Peeking
	// what is buffered cannot fail.
	if pre, err := reader.Peek(reader.Buffered()); err == nil && len(pre) > 0 {
		pc.pre = bytes.Clone(pre)
	}
	return pc, result, nil
}

// parseProxyHeader reads one mandatory PROXY header from br and returns the
// client address it assigns to the connection from socket, with the result
// label. On success br holds exactly the bytes that followed the header.
func parseProxyHeader(br *bufio.Reader, socket net.Addr) (net.Addr, string, error) {
	header, err := proxyproto.Read(br)
	if err != nil {
		var ne net.Error
		switch {
		case errors.As(err, &ne) && ne.Timeout():
			return nil, proxyResultTimeout, fmt.Errorf("%w: %w", errProxyHeader, err)
		case errors.Is(err, proxyproto.ErrNoProxyProtocol):
			return nil, proxyResultMissing, fmt.Errorf("%w: %w", errProxyHeader, err)
		default:
			return nil, proxyResultInvalid, fmt.Errorf("%w: %w", errProxyHeader, err)
		}
	}
	return clientAddr(header, socket)
}

// clientAddr returns the address a header assigns to the connection from
// socket.
func clientAddr(h *proxyproto.Header, socket net.Addr) (net.Addr, string, error) {
	if h.Command.IsLocal() {
		// LOCAL (and v1 UNKNOWN, which the parser maps to it): a health
		// check or a connection the proxy makes itself. The parser itself
		// refuses a v2 PROXY command without addresses (UNSPEC).
		return socket, proxyResultLocal, nil
	}
	switch h.TransportProtocol {
	case proxyproto.TCPv4, proxyproto.TCPv6:
		src, ok := h.SourceAddr.(*net.TCPAddr)
		if !ok {
			return nil, proxyResultInvalid, fmt.Errorf("%w: no source address", errProxyHeader)
		}
		ap := src.AddrPort()
		ip := ap.Addr().Unmap()
		if !ip.IsValid() || ip.IsUnspecified() {
			return nil, proxyResultInvalid, fmt.Errorf("%w: unspecified source address", errProxyHeader)
		}
		return net.TCPAddrFromAddrPort(netip.AddrPortFrom(ip, ap.Port())), proxyResultProxied, nil
	default:
		return nil, proxyResultInvalid, fmt.Errorf("%w: unsupported address family", errProxyHeader)
	}
}

// proxiedConn is a connection whose client address came from its PROXY
// header. Reads first return the bytes buffered behind the header.
type proxiedConn struct {
	net.Conn
	remote net.Addr
	pre    []byte
}

// RemoteAddr returns the client address of the header.
func (c *proxiedConn) RemoteAddr() net.Addr { return c.remote }

// Read returns the buffered bytes first, then reads the connection.
func (c *proxiedConn) Read(b []byte) (int, error) {
	if len(c.pre) > 0 {
		n := copy(b, c.pre)
		c.pre = c.pre[n:]
		return n, nil
	}
	return c.Conn.Read(b) //nolint:wrapcheck // net.Conn contract
}
