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

// connTracker bounds the number of open connections across all listeners
// and implements the graceful drain: once draining, every connection that is
// not transferring DATA has its reads expire, so go-smtp answers 421 and
// closes it, while a DATA transfer in progress completes first.
type connTracker struct {
	sem      chan struct{}
	draining atomic.Bool
	onOpen   func(delta int64)

	mu    sync.Mutex
	conns map[*trackedConn]struct{}
}

func newConnTracker(maxConns int, onOpen func(delta int64)) *connTracker {
	return &connTracker{
		sem:    make(chan struct{}, maxConns),
		conns:  make(map[*trackedConn]struct{}),
		onOpen: onOpen,
	}
}

func (t *connTracker) add(c net.Conn) *trackedConn {
	tc := &trackedConn{Conn: c, t: t}
	t.mu.Lock()
	t.conns[tc] = struct{}{}
	t.mu.Unlock()
	t.onOpen(1)
	return tc
}

func (t *connTracker) remove(tc *trackedConn) {
	t.mu.Lock()
	delete(t.conns, tc)
	t.mu.Unlock()
	<-t.sem
	t.onOpen(-1)
}

// drain starts draining and expires the reads of every idle connection.
func (t *connTracker) drain() {
	t.draining.Store(true)
	t.mu.Lock()
	conns := make([]*trackedConn, 0, len(t.conns))
	for c := range t.conns {
		conns = append(conns, c)
	}
	t.mu.Unlock()
	for _, c := range conns {
		c.kick()
	}
}

// closeAll closes every open connection (forced shutdown).
func (t *connTracker) closeAll() {
	t.mu.Lock()
	conns := make([]*trackedConn, 0, len(t.conns))
	for c := range t.conns {
		conns = append(conns, c)
	}
	t.mu.Unlock()
	for _, c := range conns {
		// go-smtp notices the closed socket and releases the session; an
		// error here means it was already closed.
		_ = c.Conn.Close() //nolint:gosec // see above
	}
}

// limitListener admits a connection only when the tracker has a free slot;
// otherwise it waits (the kernel backlog holds the client).
type limitListener struct {
	net.Listener
	t    *connTracker
	once sync.Once
	done chan struct{}
}

func newLimitListener(l net.Listener, t *connTracker) *limitListener {
	return &limitListener{Listener: l, t: t, done: make(chan struct{})}
}

// Accept waits for a free slot and the next connection.
func (l *limitListener) Accept() (net.Conn, error) {
	select {
	case l.t.sem <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.t.sem
		return nil, err //nolint:wrapcheck // go-smtp type-asserts net.Error to detect temporary failures
	}
	return l.t.add(c), nil
}

// Close stops Accept and closes the underlying listener.
func (l *limitListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close() //nolint:wrapcheck // net.Listener contract
}

// trackedConn is a server connection known to the tracker.
type trackedConn struct {
	net.Conn
	t         *connTracker
	mu        sync.Mutex // orders kick against busy transitions
	busy      atomic.Bool
	closeOnce sync.Once
}

// SetReadDeadline forces an expired deadline while draining, unless DATA is
// being transferred. go-smtp sets a deadline before reading every command,
// so a draining connection stops at its next command.
func (c *trackedConn) SetReadDeadline(t time.Time) error {
	if c.t.draining.Load() && !c.busy.Load() {
		t = pastDeadline
	}
	return c.Conn.SetReadDeadline(t) //nolint:wrapcheck // net.Conn contract
}

// Close closes the connection and frees its slot once.
func (c *trackedConn) Close() error {
	c.closeOnce.Do(func() { c.t.remove(c) })
	return c.Conn.Close() //nolint:wrapcheck // net.Conn contract
}

// setBusy marks the start or end of a DATA transfer.
func (c *trackedConn) setBusy(b bool) {
	c.mu.Lock()
	c.busy.Store(b)
	c.mu.Unlock()
}

// kick expires pending reads unless DATA is being transferred.
func (c *trackedConn) kick() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.busy.Load() {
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
// when cfg is not nil.
func (t *connTracker) listen(ctx context.Context, addr string, cfg *tls.Config) (net.Listener, error) {
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, err //nolint:wrapcheck // wrapped by the caller with the listener name
	}
	var out net.Listener = newLimitListener(l, t)
	if cfg != nil {
		out = tls.NewListener(out, cfg)
	}
	return out, nil
}
