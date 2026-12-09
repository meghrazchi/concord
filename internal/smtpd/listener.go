package smtpd

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// pastDeadline makes pending and future reads fail immediately.
var pastDeadline = time.Unix(1, 0)

// rejectWriteTimeout bounds the 421 written to a connection refused at
// accept.
const rejectWriteTimeout = time.Second

// Replies written at accept, before go-smtp owns the connection.
const (
	replyServerBusy = "421 4.7.0 Too many connections, try again later\r\n"
	replyIPBusy     = "421 4.7.0 Too many connections from your address, try again later\r\n"
)

// trackerLimits are the per-connection limits enforced below go-smtp.
type trackerLimits struct {
	maxConns           int
	maxPerIP           int
	authDeadline       time.Duration
	maxPreAuthCommands int64
}

// connTracker bounds the number of open connections, overall and per client
// IP, enforces the pre-AUTH limits, and implements the graceful drain: once
// draining, every connection that is not transferring DATA has its reads
// expire, so go-smtp answers 421 and closes it, while a DATA transfer in
// progress completes first.
type connTracker struct {
	limits   trackerLimits
	sem      chan struct{}
	perIP    *connCounts
	draining atomic.Bool
	onOpen   func(delta int64)
	onReject func()

	mu    sync.Mutex
	conns map[*trackedConn]struct{}
}

func newConnTracker(limits trackerLimits, onOpen func(delta int64), onReject func()) *connTracker {
	return &connTracker{
		limits:   limits,
		sem:      make(chan struct{}, limits.maxConns),
		perIP:    newConnCounts(limits.maxPerIP),
		conns:    make(map[*trackedConn]struct{}),
		onOpen:   onOpen,
		onReject: onReject,
	}
}

// admit tracks c when both the global and the per-IP limits allow it;
// otherwise it returns the reply to send before closing c.
func (t *connTracker) admit(conn net.Conn) (*trackedConn, string) {
	select {
	case t.sem <- struct{}{}:
	default:
		return nil, replyServerBusy
	}
	ip := hostOf(conn.RemoteAddr())
	if !t.perIP.acquire(ip) {
		<-t.sem
		return nil, replyIPBusy
	}
	tc := &trackedConn{Conn: conn, t: t, ip: ip, acceptedAt: time.Now()}
	t.mu.Lock()
	t.conns[tc] = struct{}{}
	t.mu.Unlock()
	t.onOpen(1)
	return tc, ""
}

func (t *connTracker) remove(tc *trackedConn) {
	t.mu.Lock()
	delete(t.conns, tc)
	t.mu.Unlock()
	t.perIP.release(tc.ip)
	<-t.sem
	t.onOpen(-1)
}

// drain starts draining and expires the reads of every idle connection.
func (t *connTracker) drain() {
	t.draining.Store(true)
	for _, c := range t.snapshot() {
		c.kick()
	}
}

// closeAll closes every open connection (forced shutdown).
func (t *connTracker) closeAll() {
	for _, c := range t.snapshot() {
		// go-smtp notices the closed socket and releases the session; an
		// error here means it was already closed.
		_ = c.Conn.Close() //nolint:gosec // see above
	}
}

func (t *connTracker) snapshot() []*trackedConn {
	t.mu.Lock()
	defer t.mu.Unlock()
	conns := make([]*trackedConn, 0, len(t.conns))
	for c := range t.conns {
		conns = append(conns, c)
	}
	return conns
}

// hostOf returns the IP of a TCP address, or its string form.
func hostOf(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	if host, _, err := net.SplitHostPort(addr.String()); err == nil {
		return host
	}
	return addr.String()
}

// limitListener admits a connection only when the tracker has room for it.
// A connection over a limit is answered 421 and closed at once (on the
// implicit-TLS listener, where no plaintext reply is possible, it is only
// closed), so clients are never parked in the kernel backlog.
type limitListener struct {
	net.Listener
	t        *connTracker
	implicit bool
}

func newLimitListener(l net.Listener, t *connTracker, implicitTLS bool) *limitListener {
	return &limitListener{Listener: l, t: t, implicit: implicitTLS}
}

// Accept returns the next connection that is within the limits.
func (l *limitListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err //nolint:wrapcheck // go-smtp type-asserts net.Error to detect temporary failures
		}
		tc, reply := l.t.admit(conn)
		if tc != nil {
			return tc, nil
		}
		l.t.onReject()
		if !l.implicit {
			// Best effort: the connection is closed either way.
			_ = conn.SetWriteDeadline(time.Now().Add(rejectWriteTimeout)) //nolint:errcheck,gosec // see above
			_, _ = conn.Write([]byte(reply))                              //nolint:errcheck,gosec // see above
		}
		_ = conn.Close() //nolint:gosec // see above
	}
}

// trackedConn is a server connection known to the tracker.
type trackedConn struct {
	net.Conn
	t          *connTracker
	ip         string
	acceptedAt time.Time

	mu        sync.Mutex   // orders kick against busy transitions
	busy      atomic.Int32 // DATA transfers in progress
	authed    atomic.Bool
	expired   atomic.Bool  // every read fails: the connection is being closed
	reads     atomic.Int64 // command reads before AUTH succeeded
	dataUntil atomic.Int64 // absolute DATA deadline (Unix ns), 0 when none
	closeOnce sync.Once
}

// SetReadDeadline applies the connection limits to every deadline go-smtp
// sets (it sets one before reading each command, and the DATA reader before
// each read):
//   - while draining, reads expire at once unless DATA is being transferred;
//   - before AUTH, reads expire at the authentication deadline counted from
//     accept, and at once after the pre-AUTH command budget is spent;
//   - during DATA, reads never extend past the absolute DATA deadline.
//
// go-smtp answers an expired read with 421 4.4.2 and closes the connection.
func (c *trackedConn) SetReadDeadline(deadline time.Time) error {
	switch {
	case c.expired.Load():
		deadline = pastDeadline
	case c.t.draining.Load() && c.busy.Load() == 0:
		deadline = pastDeadline
	case !c.authed.Load() && c.reads.Add(1) > c.t.limits.maxPreAuthCommands:
		deadline = pastDeadline
	default:
		if !c.authed.Load() {
			deadline = earliest(deadline, c.acceptedAt.Add(c.t.limits.authDeadline))
		}
		if until := c.dataUntil.Load(); until != 0 {
			deadline = earliest(deadline, time.Unix(0, until))
		}
	}
	return c.Conn.SetReadDeadline(deadline) //nolint:wrapcheck // net.Conn contract
}

// Close closes the connection and frees its slot once.
func (c *trackedConn) Close() error {
	c.closeOnce.Do(func() { c.t.remove(c) })
	return c.Conn.Close() //nolint:wrapcheck // net.Conn contract
}

// beginData marks the start of a DATA transfer that must end by until.
func (c *trackedConn) beginData(until time.Time) {
	c.mu.Lock()
	c.busy.Add(1)
	c.dataUntil.Store(until.UnixNano())
	c.mu.Unlock()
}

// endData marks the end of the transfer begun with until.
func (c *trackedConn) endData(until time.Time) {
	c.mu.Lock()
	c.busy.Add(-1)
	c.dataUntil.CompareAndSwap(until.UnixNano(), 0)
	c.mu.Unlock()
}

// expire fails the pending read and every later one, so go-smtp answers
// 421 at the next command and closes the connection.
func (c *trackedConn) expire() {
	c.expired.Store(true)
	// A failure means the connection is already closed.
	_ = c.Conn.SetReadDeadline(pastDeadline) //nolint:errcheck,gosec // see above
}

// setAuthenticated lifts (or, on logout, restores) the pre-AUTH limits.
func (c *trackedConn) setAuthenticated(b bool) { c.authed.Store(b) }

// kick expires pending reads unless DATA is being transferred.
func (c *trackedConn) kick() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.busy.Load() == 0 {
		// A failure means the connection is already closed: nothing to stop.
		_ = c.Conn.SetReadDeadline(pastDeadline) //nolint:errcheck,gosec // see above
	}
}

// trackedOf returns the tracked connection under c (unwrapping TLS).
func trackedOf(c net.Conn) *trackedConn {
	if tc, ok := c.(*tls.Conn); ok {
		c = tc.NetConn()
	}
	if tracked, ok := c.(*trackedConn); ok {
		return tracked
	}
	return nil
}

// listen binds addr with the limit and tracking wrappers, adding implicit TLS
// when cfg is not nil. With trusted proxies configured, the PROXY header is
// read first (below the limits, so they count the client address, and below
// TLS, which starts after the header).
func (t *connTracker) listen(ctx context.Context, addr string, cfg *tls.Config, proxy proxySettings) (net.Listener, error) {
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, err //nolint:wrapcheck // wrapped by the caller with the listener name
	}
	if len(proxy.trust) > 0 {
		l = newProxyListener(l, proxy)
	}
	var out net.Listener = newLimitListener(l, t, cfg != nil)
	if cfg != nil {
		out = tls.NewListener(out, cfg)
	}
	return out, nil
}
