package edgecert

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"
)

// proxyV2Signature opens every PROXY protocol v2 header.
var proxyV2Signature = []byte("\r\n\r\n\x00\r\nQUIT\n")

// proxyHeaderTimeout bounds the wait for the header of a new connection.
const proxyHeaderTimeout = 5 * time.Second

// maxProxyHeader bounds the header past the 16-byte fixed part (addresses
// and TLVs).
const maxProxyHeader = 1 << 10

// ProxyListener wraps listener so every connection must open with a PROXY
// protocol v2 header (as Traefik sends with proxyProtocol version 2 on a TLS
// passthrough route), and reports the client address from it. A connection
// without a valid header is closed: only the ingress, reachable through the
// network policy alone, may speak to this listener, and its header carries
// the real client address for the per-address rate limit and audit.
func ProxyListener(listener net.Listener) net.Listener { return &proxyListener{Listener: listener} }

type proxyListener struct{ net.Listener }

func (l *proxyListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err //nolint:wrapcheck // net.Listener contract: callers match net errors
	}
	return &proxyConn{Conn: conn, reader: bufio.NewReader(conn)}, nil
}

type proxyConn struct {
	net.Conn
	reader *bufio.Reader
	once   sync.Once
	client net.Addr
	err    error
}

// handshake reads the header once, before the first read.
func (c *proxyConn) handshake() error {
	c.once.Do(func() {
		_ = c.SetReadDeadline(time.Now().Add(proxyHeaderTimeout)) //nolint:errcheck,gosec // deadline on a connection that is read next; a failure surfaces on read
		c.client, c.err = readProxyHeader(c.reader)
		_ = c.SetReadDeadline(time.Time{}) //nolint:errcheck,gosec // deadline on a connection that is read next; a failure surfaces on read
	})
	return c.err
}

func (c *proxyConn) Read(p []byte) (int, error) {
	if err := c.handshake(); err != nil {
		_ = c.Close() //nolint:gosec // closing a rejected connection
		return 0, err
	}
	return c.reader.Read(p) //nolint:wrapcheck // io.Reader contract
}

// RemoteAddr is the client address from the header (the proxy's when the
// header carries none).
func (c *proxyConn) RemoteAddr() net.Addr {
	if err := c.handshake(); err == nil && c.client != nil {
		return c.client
	}
	return c.Conn.RemoteAddr()
}

var errBadProxyHeader = errors.New("edgecert: connection without a valid PROXY protocol v2 header")

// readProxyHeader parses one PROXY protocol v2 header. LOCAL (health check)
// headers return a nil address.
func readProxyHeader(reader *bufio.Reader) (net.Addr, error) {
	fixed := make([]byte, 16)
	if _, err := io.ReadFull(reader, fixed); err != nil || !bytes.Equal(fixed[:12], proxyV2Signature) {
		return nil, errBadProxyHeader
	}
	version, command := fixed[12]>>4, fixed[12]&0x0f
	length := int(fixed[14])<<8 | int(fixed[15])
	if version != 2 || command > 1 || length > maxProxyHeader {
		return nil, errBadProxyHeader
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(reader, body); err != nil {
		return nil, errBadProxyHeader
	}
	if command == 0 {
		return nil, nil //nolint:nilnil // LOCAL: no client address
	}
	var addrLen int
	switch fixed[13] {
	case 0x11: // TCP over IPv4
		addrLen = 4
	case 0x21: // TCP over IPv6
		addrLen = 16
	default:
		return nil, errBadProxyHeader
	}
	if len(body) < 2*addrLen+4 {
		return nil, errBadProxyHeader
	}
	source, ok := netip.AddrFromSlice(body[:addrLen])
	if !ok {
		return nil, errBadProxyHeader
	}
	port := uint16(body[2*addrLen])<<8 | uint16(body[2*addrLen+1])
	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(source, port)), nil
}
