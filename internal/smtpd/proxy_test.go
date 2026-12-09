package smtpd

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
	"github.com/pires/go-proxyproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

// Test addresses (RFC 5737 / RFC 3849 documentation ranges).
const (
	clientA = "192.0.2.10"
	clientB = "192.0.2.11"
)

func v1Header(src string) string {
	return "PROXY TCP4 " + src + " 198.51.100.1 40000 587\r\n"
}

// v2Header formats a v2 header; tlvs are appended as is.
func v2Header(t *testing.T, cmd proxyproto.ProtocolVersionAndCommand, proto proxyproto.AddressFamilyAndProtocol, src, dst net.Addr, tlvs ...proxyproto.TLV) []byte {
	t.Helper()
	h := &proxyproto.Header{Version: 2, Command: cmd, TransportProtocol: proto, SourceAddr: src, DestinationAddr: dst}
	if len(tlvs) > 0 {
		require.NoError(t, h.SetTLVs(tlvs))
	}
	b, err := h.Format()
	require.NoError(t, err)
	return b
}

func tcpAddr(s string) *net.TCPAddr { return net.TCPAddrFromAddrPort(netip.MustParseAddrPort(s)) }

func mustPrefixes(t *testing.T, entries ...string) []netip.Prefix {
	t.Helper()
	p, err := ParseTrustedCIDRs(entries)
	require.NoError(t, err)
	return p
}

func TestParseTrustedCIDRs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		entries []string
		want    []string
		wantErr string
	}{
		{"none", nil, []string{}, ""},
		{"set but empty", []string{" "}, nil, ""},
		{"cidrs", []string{"10.0.0.0/16", " 2001:db8::/32 "}, []string{"10.0.0.0/16", "2001:db8::/32"}, ""},
		{"single address", []string{"10.0.0.5", "2001:db8::5"}, []string{"10.0.0.5/32", "2001:db8::5/128"}, ""},
		{"masked", []string{"10.1.2.3/8"}, []string{"10.0.0.0/8"}, ""},
		{"ipv4-mapped", []string{"::ffff:10.0.0.0/104"}, []string{"10.0.0.0/8"}, ""},
		{"trust all v4", []string{"0.0.0.0/0"}, nil, "trusts every address"},
		{"trust all v6", []string{"::/0"}, nil, "trusts every address"},
		{"trust all mapped", []string{"::ffff:0.0.0.0/96"}, nil, "trusts every address"},
		{"mixed mapped", []string{"::ffff:0.0.0.0/64"}, nil, "IPv4-mapped"},
		{"garbage", []string{"lb.internal"}, nil, "not a CIDR"},
		{"bad prefix", []string{"10.0.0.0/33"}, nil, "not a CIDR"},
		{"zone", []string{"fe80::1%eth0"}, nil, "not a CIDR"},
		{"empty entry", []string{"10.0.0.0/8", ""}, nil, "not a CIDR"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseTrustedCIDRs(tt.entries)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.want == nil {
				assert.Nil(t, got)
				return
			}
			strs := make([]string, 0, len(got))
			for _, p := range got {
				strs = append(strs, p.String())
			}
			assert.Equal(t, tt.want, strs)
		})
	}
}

func TestProxyTrust(t *testing.T) {
	t.Parallel()
	trust := proxyTrust(mustPrefixes(t, "10.0.0.0/16", "2001:db8::/32"))
	assert.True(t, trust.trusts(tcpAddr("10.0.3.4:1")))
	assert.True(t, trust.trusts(tcpAddr("[::ffff:10.0.3.4]:1")), "IPv4-mapped peers are unmapped")
	assert.True(t, trust.trusts(tcpAddr("[2001:db8::1]:1")))
	assert.False(t, trust.trusts(tcpAddr("10.1.0.1:1")))
	assert.False(t, trust.trusts(tcpAddr("127.0.0.1:1")))
	assert.False(t, trust.trusts(&net.UnixAddr{Name: "/x", Net: "unix"}), "only TCP peers are trusted")
	assert.False(t, trust.trusts(nil))
}

// socketAddr stands for the load balancer's address.
var socketAddr = tcpAddr("10.0.0.2:51000")

func TestParseProxyHeader(t *testing.T) {
	t.Parallel()
	v4src, v4dst := tcpAddr(clientA+":40000"), tcpAddr("198.51.100.1:587")
	v6src, v6dst := tcpAddr("[2001:db8::10]:40000"), tcpAddr("[2001:db8::1]:587")
	tlv := proxyproto.TLV{Type: proxyproto.PP2_TYPE_AUTHORITY, Value: []byte("smtp.concord.example")}
	noop := proxyproto.TLV{Type: proxyproto.PP2_TYPE_NOOP, Value: make([]byte, 200)}
	tooLong := v2Header(t, proxyproto.PROXY, proxyproto.TCPv4, v4src, v4dst)
	tooLong[14], tooLong[15] = 0x20, 0x00 // 8192 bytes follow
	tests := []struct {
		name   string
		in     []byte
		want   string // client address, or "socket"
		result string
	}{
		{"v1 tcp4", []byte(v1Header(clientA)), clientA + ":40000", proxyResultProxied},
		{"v1 tcp6", []byte("PROXY TCP6 2001:db8::10 2001:db8::1 40000 587\r\n"), "[2001:db8::10]:40000", proxyResultProxied},
		{"v1 unknown", []byte("PROXY UNKNOWN\r\n"), "socket", proxyResultLocal},
		{"v1 unknown with addresses", []byte("PROXY UNKNOWN 1.2.3.4 5.6.7.8 1 2\r\n"), "socket", proxyResultLocal},
		{"v2 tcp4", v2Header(t, proxyproto.PROXY, proxyproto.TCPv4, v4src, v4dst), clientA + ":40000", proxyResultProxied},
		{"v2 tcp6", v2Header(t, proxyproto.PROXY, proxyproto.TCPv6, v6src, v6dst), "[2001:db8::10]:40000", proxyResultProxied},
		{"v2 tlvs ignored", v2Header(t, proxyproto.PROXY, proxyproto.TCPv4, v4src, v4dst, tlv, noop), clientA + ":40000", proxyResultProxied},
		{"v2 local", v2Header(t, proxyproto.LOCAL, proxyproto.UNSPEC, nil, nil), "socket", proxyResultLocal},
		{"v2 local with addresses", v2Header(t, proxyproto.LOCAL, proxyproto.TCPv4, v4src, v4dst), "socket", proxyResultLocal},
		{"v2 proxy without addresses", v2Header(t, proxyproto.PROXY, proxyproto.UNSPEC, nil, nil), "", proxyResultInvalid},
		{"v2 udp", v2Header(t, proxyproto.PROXY, proxyproto.UDPv4,
			&net.UDPAddr{IP: net.ParseIP(clientA), Port: 1}, &net.UDPAddr{IP: net.ParseIP("198.51.100.1"), Port: 2}), "", proxyResultInvalid},
		{"v2 unix", v2Header(t, proxyproto.PROXY, proxyproto.UnixStream,
			&net.UnixAddr{Name: "/a", Net: "unix"}, &net.UnixAddr{Name: "/b", Net: "unix"}), "", proxyResultInvalid},
		{"v1 unspecified source", []byte(v1Header("0.0.0.0")), "", proxyResultInvalid},
		{"v2 too long", tooLong, "", proxyResultInvalid},
		{"v2 truncated", v2Header(t, proxyproto.PROXY, proxyproto.TCPv4, v4src, v4dst)[:20], "", proxyResultInvalid},
		{"v1 malformed", []byte("PROXY TCP4 192.0.2.10\r\n"), "", proxyResultInvalid},
		{"v1 bad address", []byte(v1Header("192.0.2.300")), "", proxyResultInvalid},
		{"v1 bare lf", []byte("PROXY TCP4 192.0.2.10 198.51.100.1 40000 587\n"), "", proxyResultInvalid},
		{"v1 too long", []byte("PROXY TCP4 " + strings.Repeat("1", 200) + "\r\n"), "", proxyResultInvalid},
		{"smtp instead", []byte("EHLO client.test\r\n"), "", proxyResultMissing},
		{"empty", nil, "", proxyResultMissing},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rest := "EHLO client.test\r\n"
			if tt.want == "" {
				rest = "" // a truncated header must not be completed by what follows
			}
			reader := bufio.NewReaderSize(bytes.NewReader(append(append([]byte(nil), tt.in...), rest...)), proxyReadBuffer)
			addr, result, err := parseProxyHeader(reader, socketAddr)
			assert.Equal(t, tt.result, result)
			if tt.want == "" {
				require.ErrorIs(t, err, errProxyHeader)
				assert.Nil(t, addr)
				return
			}
			require.NoError(t, err)
			if tt.want == "socket" {
				assert.Equal(t, socketAddr, addr)
			} else {
				assert.Equal(t, tt.want, addr.String())
			}
			after, err := io.ReadAll(reader)
			require.NoError(t, err)
			assert.Equal(t, rest, string(after), "the bytes after the header are untouched")
		})
	}
}

func TestParseProxyHeaderTimeout(t *testing.T) {
	t.Parallel()
	_, result, err := parseProxyHeader(bufio.NewReader(timeoutReader{}), socketAddr)
	assert.Equal(t, proxyResultTimeout, result)
	require.ErrorIs(t, err, errProxyHeader)
}

type timeoutReader struct{}

func (timeoutReader) Read([]byte) (int, error) { return 0, timeoutError{} }

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

// pipePair returns both ends of an in-memory connection, closed at cleanup.
func pipePair(t *testing.T) (server, client net.Conn) {
	t.Helper()
	server, client = net.Pipe()
	t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
	return server, client
}

func TestReadProxyHeader(t *testing.T) {
	t.Parallel()
	t.Run("header then data", func(t *testing.T) {
		t.Parallel()
		server, client := pipePair(t)
		go func() { _, _ = client.Write([]byte(v1Header(clientA) + "hello")) }()
		proxied, result, err := readProxyHeader(server, time.Second)
		require.NoError(t, err)
		assert.Equal(t, proxyResultProxied, result)
		assert.Equal(t, clientA+":40000", proxied.RemoteAddr().String())
		assert.Equal(t, server.LocalAddr(), proxied.LocalAddr())
		buf := make([]byte, 3)
		n, err := proxied.Read(buf)
		require.NoError(t, err)
		assert.Equal(t, "hel", string(buf[:n]))
		go func() { _, _ = client.Write([]byte("!")) }()
		rest := make([]byte, 8)
		n, err = io.ReadAtLeast(proxied, rest, 3)
		require.NoError(t, err)
		assert.Equal(t, "lo!", string(rest[:n]))
	})
	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		server, _ := pipePair(t)
		_, result, err := readProxyHeader(server, 20*time.Millisecond)
		require.ErrorIs(t, err, errProxyHeader)
		assert.Equal(t, proxyResultTimeout, result)
	})
	t.Run("partial header is a timeout", func(t *testing.T) {
		t.Parallel()
		server, client := pipePair(t)
		go func() { _, _ = client.Write([]byte("\r\n\r\n")) }() // start of the v2 signature
		_, result, err := readProxyHeader(server, 50*time.Millisecond)
		require.ErrorIs(t, err, errProxyHeader)
		assert.Equal(t, proxyResultTimeout, result)
	})
	t.Run("closed connection", func(t *testing.T) {
		t.Parallel()
		server, _ := pipePair(t)
		require.NoError(t, server.Close())
		_, result, err := readProxyHeader(server, time.Second)
		require.Error(t, err)
		assert.Equal(t, proxyResultInvalid, result)
	})
	t.Run("deadline reset fails", func(t *testing.T) {
		t.Parallel()
		server, client := pipePair(t)
		go func() { _, _ = client.Write([]byte(v1Header(clientA))) }()
		_, result, err := readProxyHeader(&flakyDeadline{Conn: server, failAfter: 1}, time.Second)
		require.Error(t, err)
		assert.Equal(t, proxyResultInvalid, result)
	})
}

// flakyDeadline fails SetReadDeadline after failAfter successful calls.
type flakyDeadline struct {
	net.Conn
	mu        sync.Mutex
	failAfter int
}

func (c *flakyDeadline) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failAfter == 0 {
		return errors.New("deadline refused")
	}
	c.failAfter--
	return c.Conn.SetReadDeadline(t)
}

// results collects the result labels reported by a proxy listener.
type results struct {
	mu  sync.Mutex
	got []string
}

func (r *results) add(s string) {
	r.mu.Lock()
	r.got = append(r.got, s)
	r.mu.Unlock()
}

func (r *results) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.got...)
}

func newTestProxyListener(t *testing.T, trust string, maxPending int, timeout time.Duration) (*proxyListener, *results) {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	res := &results{}
	p := newProxyListener(l, proxySettings{
		trust: proxyTrust(mustPrefixes(t, trust)), timeout: timeout, maxPending: maxPending, result: res.add,
	})
	t.Cleanup(func() { _ = p.Close() })
	return p, res
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	var d net.Dialer
	c, err := d.DialContext(t.Context(), "tcp", addr)
	require.NoError(t, err)
	require.NoError(t, c.SetDeadline(time.Now().Add(waitTimeout)))
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func accept(t *testing.T, l net.Listener) net.Conn {
	t.Helper()
	c, err := l.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// assertClosed checks that the server closed c without sending anything.
func assertClosed(t *testing.T, c net.Conn) {
	t.Helper()
	n, err := c.Read(make([]byte, 64))
	assert.Zero(t, n)
	require.Error(t, err)
}

func TestProxyListenerTrusted(t *testing.T) {
	t.Parallel()
	listener, res := newTestProxyListener(t, "127.0.0.0/8", 8, waitTimeout)
	c := dial(t, listener.Addr().String())
	_, err := c.Write([]byte(v1Header(clientA)))
	require.NoError(t, err)
	serverConn := accept(t, listener)
	assert.Equal(t, clientA+":40000", serverConn.RemoteAddr().String())

	// No header from a trusted peer: closed, and the next one is accepted.
	bad := dial(t, listener.Addr().String())
	_, err = bad.Write([]byte("EHLO client.test\r\n"))
	require.NoError(t, err)
	assertClosed(t, bad)
	good := dial(t, listener.Addr().String())
	_, err = good.Write(v2Header(t, proxyproto.LOCAL, proxyproto.UNSPEC, nil, nil))
	require.NoError(t, err)
	serverConn = accept(t, listener)
	assert.Equal(t, good.LocalAddr().String(), serverConn.RemoteAddr().String(), "LOCAL keeps the socket address")
	assert.ElementsMatch(t, []string{proxyResultProxied, proxyResultMissing, proxyResultLocal}, res.list())
}

func TestProxyListenerUntrustedIsNeverParsed(t *testing.T) {
	t.Parallel()
	p, res := newTestProxyListener(t, "10.0.0.0/8", 8, waitTimeout)
	c := dial(t, p.Addr().String())
	header := v1Header(clientA)
	_, err := c.Write([]byte(header))
	require.NoError(t, err)
	sc := accept(t, p)
	assert.Equal(t, c.LocalAddr().String(), sc.RemoteAddr().String(), "an untrusted peer keeps its own address")
	got := make([]byte, len(header))
	_, err = io.ReadFull(sc, got)
	require.NoError(t, err)
	assert.Equal(t, header, string(got), "the header bytes reach the server unparsed")
	assert.Empty(t, res.list())
}

func TestProxyListenerTimeoutAndOverload(t *testing.T) {
	t.Parallel()
	p, res := newTestProxyListener(t, "127.0.0.0/8", 1, 300*time.Millisecond)
	silent := dial(t, p.Addr().String())
	require.Eventually(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.reading) == 1
	}, waitTimeout, time.Millisecond)
	// The only header slot is taken: the next trusted peer is refused.
	over := dial(t, p.Addr().String())
	assertClosed(t, over)
	// The silent peer runs out of time.
	assertClosed(t, silent)
	require.Eventually(t, func() bool { return len(res.list()) == 2 }, waitTimeout, time.Millisecond)
	assert.ElementsMatch(t, []string{proxyResultOverload, proxyResultTimeout}, res.list())
}

func TestProxyListenerClose(t *testing.T) {
	t.Parallel()
	listener, _ := newTestProxyListener(t, "127.0.0.0/8", 8, waitTimeout)
	pending := dial(t, listener.Addr().String()) // header never sent
	ready := dial(t, listener.Addr().String())   // header read, never accepted
	_, err := ready.Write([]byte(v1Header(clientA)))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		listener.mu.Lock()
		defer listener.mu.Unlock()
		return len(listener.reading) == 1
	}, waitTimeout, time.Millisecond)

	require.NoError(t, listener.Close())
	assertClosed(t, pending)
	assertClosed(t, ready)
	_, err = listener.Accept()
	require.ErrorIs(t, err, net.ErrClosed)
	require.Error(t, listener.Close(), "the socket is already closed")
	assert.False(t, listener.track(nil), "nothing is tracked after Close")
}

func TestProxyListenerUntrustedClosedBeforeAccept(t *testing.T) {
	t.Parallel()
	p, _ := newTestProxyListener(t, "10.0.0.0/8", 8, waitTimeout)
	c := dial(t, p.Addr().String())
	_, err := c.Write([]byte("x"))
	require.NoError(t, err)
	require.NoError(t, p.Close())
	assertClosed(t, c)
}

// errListener returns a scripted sequence of Accept errors.
type errListener struct {
	net.Listener
	errs chan error
}

func (l *errListener) Accept() (net.Conn, error) {
	if err, ok := <-l.errs; ok {
		return nil, err
	}
	return nil, net.ErrClosed
}

func (l *errListener) Close() error { return nil }

func TestProxyListenerForwardsAcceptErrors(t *testing.T) {
	t.Parallel()
	errs := make(chan error, 2)
	boom := errors.New("too many open files")
	errs <- boom
	errs <- net.ErrClosed
	close(errs)
	p := newProxyListener(&errListener{errs: errs}, proxySettings{trust: proxyTrust(mustPrefixes(t, "10.0.0.0/8")), maxPending: 1, timeout: time.Second, result: func(string) {}})
	_, err := p.Accept()
	require.ErrorIs(t, err, boom)
	_, err = p.Accept()
	require.ErrorIs(t, err, net.ErrClosed)
	require.NoError(t, p.Close())
	_, err = p.Accept()
	require.ErrorIs(t, err, net.ErrClosed)
}

func TestProxyListenerClosedWhileForwardingError(t *testing.T) {
	t.Parallel()
	errs := make(chan error, 1)
	errs <- errors.New("transient")
	p := newProxyListener(&errListener{errs: errs}, proxySettings{maxPending: 1, result: func(string) {}})
	close(errs)
	require.NoError(t, p.Close()) // run is blocked forwarding the error
}

// proxyHarness starts a server whose listeners require PROXY headers from
// loopback peers (the "load balancer" of these tests).
func proxyHarness(t *testing.T, trust string, mutate func(*Options)) *harness {
	t.Helper()
	return newHarness(t, func(o *Options) {
		o.ProxyTrustedCIDRs = mustPrefixes(t, trust)
		o.ProxyHeaderTimeout = waitTimeout
		if mutate != nil {
			mutate(o)
		}
	})
}

// dialProxied connects to a listener and sends header first.
func (h *harness) dialProxied(t *testing.T, listener string, header []byte) net.Conn {
	t.Helper()
	c := dial(t, h.addr(listener))
	_, err := c.Write(header)
	require.NoError(t, err)
	return c
}

// proxiedSMTPS returns an SMTP client on 465 that the server sees as src.
func (h *harness) proxiedSMTPS(t *testing.T, src string) *smtp.Client {
	t.Helper()
	c := h.dialProxied(t, ListenerSMTPS, []byte(v1Header(src)))
	cl := smtp.NewClient(tls.Client(c, clientTLS()))
	t.Cleanup(func() { _ = cl.Close() })
	require.NoError(t, cl.Hello("client.test"))
	return cl
}

func TestProxyProtocolPerIPCap(t *testing.T) {
	t.Parallel()
	harness := proxyHarness(t, "127.0.0.0/8", func(o *Options) { o.MaxConnsPerIP = 1 })

	// Two clients behind the same load balancer are counted apart.
	a := textproto.NewConn(harness.dialProxied(t, ListenerSubmission, []byte(v1Header(clientA))))
	code, _, err := a.ReadResponse(220)
	require.NoError(t, err, code)
	b := textproto.NewConn(harness.dialProxied(t, ListenerSubmission, v2Header(t, proxyproto.PROXY, proxyproto.TCPv4,
		tcpAddr(clientB+":1"), tcpAddr("198.51.100.1:587"))))
	_, _, err = b.ReadResponse(220)
	require.NoError(t, err)

	// A second connection of the first client is over its cap.
	again := textproto.NewConn(harness.dialProxied(t, ListenerSubmission, []byte(v1Header(clientA))))
	code, msg, err := again.ReadResponse(0)
	require.NoError(t, err)
	assert.Equal(t, 421, code)
	assert.Contains(t, msg, "your address")
}

func TestProxyProtocolLockoutUsesClientAddress(t *testing.T) {
	t.Parallel()
	harness := proxyHarness(t, "127.0.0.0/8", nil)
	user, pass := harness.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
	bad := strings.Repeat("a", authn.SecretLen)
	for range 5 {
		c := harness.proxiedSMTPS(t, clientA)
		assert.Equal(t, 535, smtpErr(t, c.Auth(sasl.NewPlainClient("", user, bad))).Code)
	}
	assert.True(t, harness.srv.lockout.Locked(clientA))
	assert.False(t, harness.srv.lockout.Locked("127.0.0.1"), "the load balancer is never locked out")

	// The locked client is refused; another client of the same balancer is not.
	locked := harness.proxiedSMTPS(t, clientA)
	assert.Equal(t, 454, smtpErr(t, locked.Auth(sasl.NewPlainClient("", user, pass))).Code)
	other := harness.proxiedSMTPS(t, clientB)
	require.NoError(t, other.Auth(sasl.NewPlainClient("", user, pass)))
	_, err := send(t, other, []string{"ana@example.org"}, message("From: billing@acme.test\nSubject: x\n", "hi\r\n"))
	require.NoError(t, err)

	// Logs carry neither address.
	assert.NotContains(t, harness.logs.String(), clientA)
	assert.NotContains(t, harness.logs.String(), clientB)
}

func TestProxyProtocolRejectsTrustedPeerWithoutHeader(t *testing.T) {
	t.Parallel()
	harness := proxyHarness(t, "127.0.0.0/8", func(o *Options) { o.ProxyHeaderTimeout = 200 * time.Millisecond })
	for name, first := range map[string][]byte{
		"smtp":      []byte("EHLO client.test\r\n"),
		"malformed": []byte("PROXY TCP4 nope\r\n"),
		"silent":    nil,
	} {
		c := dial(t, harness.addr(ListenerSubmission))
		if first != nil {
			_, err := c.Write(first)
			require.NoError(t, err, name)
		}
		assertClosed(t, c)
	}
	require.Eventually(t, func() bool {
		return strings.Count(harness.logs.String(), "smtp proxy header rejected") == 3
	}, waitTimeout, time.Millisecond)
	for _, r := range []string{proxyResultMissing, proxyResultInvalid, proxyResultTimeout} {
		assert.Contains(t, harness.logs.String(), `"result":"`+r+`"`)
	}
	for _, line := range strings.Split(harness.logs.String(), "\n") {
		if strings.Contains(line, "proxy header") {
			assert.NotContains(t, line, "127.0.0.1", "rejections log no address")
		}
	}
}

func TestProxyProtocolLocalHealthCheck(t *testing.T) {
	t.Parallel()
	h := proxyHarness(t, "127.0.0.0/8", func(o *Options) { o.MaxConnsPerIP = 1 })
	c := textproto.NewConn(h.dialProxied(t, ListenerSubmission, v2Header(t, proxyproto.LOCAL, proxyproto.UNSPEC, nil, nil)))
	_, _, err := c.ReadResponse(220)
	require.NoError(t, err)
	require.NoError(t, c.PrintfLine("QUIT"))
	_, _, err = c.ReadResponse(221)
	require.NoError(t, err)
}

func TestProxyProtocolUntrustedPeerCannotSpoof(t *testing.T) {
	t.Parallel()
	// Only 10.0.0.0/8 may send headers; the test client is 127.0.0.1.
	harness := proxyHarness(t, "10.0.0.0/8", func(o *Options) { o.MaxConnsPerIP = 1 })
	c := textproto.NewConn(dial(t, harness.addr(ListenerSubmission)))
	_, _, err := c.ReadResponse(220)
	require.NoError(t, err, "an untrusted peer is greeted without a header")
	require.NoError(t, c.PrintfLine("%s", strings.TrimSuffix(v1Header(clientA), "\r\n")))
	code, _, err := c.ReadResponse(0)
	var perr *textproto.Error
	if err != nil {
		require.ErrorAs(t, err, &perr)
	}
	assert.Equal(t, 5, code/100, "a PROXY line is an unknown SMTP command")

	// The connection still counts as 127.0.0.1: a "different" client is
	// over the per-IP cap of the real address.
	again := textproto.NewConn(harness.dialProxied(t, ListenerSubmission, []byte(v1Header(clientB))))
	code, msg, err := again.ReadResponse(0)
	require.NoError(t, err)
	assert.Equal(t, 421, code)
	assert.Contains(t, msg, "your address")
}

func TestNewRejectsBadProxyPrefixes(t *testing.T) {
	t.Parallel()
	for _, prefix := range []netip.Prefix{
		{},
		netip.MustParsePrefix("0.0.0.0/0"),
		netip.MustParsePrefix("10.1.2.3/8"),
		netip.MustParsePrefix("::ffff:10.0.0.0/104"),
	} {
		_, err := New(Options{
			Hostname: "smtp.test", SubmissionAddr: ":0", TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12},
			Credentials:       corev1connect.NewCredentialServiceClient(http.DefaultClient, "http://core.test"),
			Messages:          corev1connect.NewMessageServiceClient(http.DefaultClient, "http://core.test"),
			ProxyTrustedCIDRs: []netip.Prefix{prefix},
		})
		require.ErrorIs(t, err, ErrConfig, prefix.String())
	}
}
