// Package testnet gives tests network addresses with a guaranteed behavior.
//
// A test that needs "a server that is down" must not start a server, close
// it and dial its old address: tests run in parallel, and the kernel hands
// the freed port to the next test that listens, so the "down" server answers
// (TestServerDownIsUnavailable reached another test's Valkey).
// DeadAddr keeps the port reserved for the whole test instead,
// RefusingHTTPClient refuses without any port at all, and UnreachableAddr
// fails every dial on any machine.
package testnet

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"sync"
	"syscall"
	"testing"
)

// UnreachableAddr is a TCP address every dial to fails as a dial error
// (*net.OpError with Op "dial": connection refused on Linux, "can't assign
// requested address" on macOS), because no server can listen on port 0. Use
// it when the code under test dials itself and the test needs the dial, not
// the connection, to fail.
const UnreachableAddr = "127.0.0.1:0"

// DeadAddr returns a 127.0.0.1 TCP address whose server is down: every
// connection is reset as soon as it is made (the client sees "connection
// reset by peer" or EOF), until the test ends. The port stays held by the
// test, so no other server can take it in the meantime.
func DeadAddr(tb testing.TB) string {
	tb.Helper()
	listener, err := (&net.ListenConfig{}).Listen(tb.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("testnet: listen: %v", err)
	}
	var stopped sync.WaitGroup
	stopped.Go(func() { resetAll(listener) })
	tb.Cleanup(func() {
		if err := listener.Close(); err != nil {
			tb.Logf("testnet: close: %v", err)
		}
		stopped.Wait()
	})
	return listener.Addr().String()
}

// DeadURL is DeadAddr as an http:// base URL.
func DeadURL(tb testing.TB) string {
	tb.Helper()
	return "http://" + DeadAddr(tb)
}

// resetAll accepts and resets connections until the listener is closed.
func resetAll(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			continue
		}
		reset(conn)
	}
}

// reset closes conn with an RST instead of a FIN. Its errors are dropped:
// the connection is being thrown away, and the client sees it fail either
// way.
func reset(conn net.Conn) {
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		if err := tcpConn.SetLinger(0); err != nil {
			conn.Close() //nolint:gosec // see reset
			return
		}
	}
	conn.Close() //nolint:gosec // see reset
}

// RefusingHTTPClient returns an HTTP client whose every dial fails with
// "connection refused" (a *net.OpError with Op "dial" wrapping
// syscall.ECONNREFUSED), for code that treats a refused connection
// differently from one that broke after connecting. Nothing is dialed.
func RefusingHTTPClient() *http.Client {
	transport := &http.Transport{
		DialContext: func(_ context.Context, network, _ string) (net.Conn, error) {
			return nil, &net.OpError{Op: "dial", Net: network, Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
		},
	}
	return &http.Client{Transport: transport}
}
