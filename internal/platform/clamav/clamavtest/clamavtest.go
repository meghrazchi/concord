// Package clamavtest is a fake clamd for tests: it speaks PING and
// INSTREAM over TCP on a loopback port and reports the EICAR test string as
// "Eicar-Test-Signature FOUND".
package clamavtest

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"
)

// EICAR is the standard antivirus test file.
const EICAR = `X5O!P%@AP[4\PZX54(P^)7CC)7}$EICAR-STANDARD-ANTIVIRUS-TEST-FILE!$H+H*`

// Mode selects how the fake answers.
type Mode int

// Modes.
const (
	// Normal scans for EICAR.
	Normal Mode = iota
	// Error answers every scan with a clamd error.
	Error
	// Hang reads the request and never answers.
	Hang
)

// Server is a fake clamd.
type Server struct {
	// Addr is the listening host:port.
	Addr string

	ln    net.Listener
	mu    sync.Mutex
	mode  Mode
	scans int
}

// New starts a fake clamd closed with the test.
func New(tb testing.TB) *Server {
	tb.Helper()
	ln, err := (&net.ListenConfig{}).Listen(tb.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("clamavtest: listen: %v", err)
	}
	s := &Server{Addr: ln.Addr().String(), ln: ln}
	go s.serve()
	tb.Cleanup(func() {
		if err := ln.Close(); err != nil {
			tb.Logf("clamavtest: close: %v", err)
		}
	})
	return s
}

// SetMode changes how the server answers.
func (s *Server) SetMode(m Mode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mode = m
}

// Scans returns the number of INSTREAM commands served.
func (s *Server) Scans() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scans
}

func (s *Server) serve() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(c)
	}
}

func (s *Server) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }() //nolint:gosec // test server: the client sees any failure
	reader := bufio.NewReader(conn)
	cmd, err := reader.ReadString(0)
	if err != nil {
		return
	}
	s.mu.Lock()
	mode := s.mode
	s.mu.Unlock()
	switch cmd {
	case "zPING\x00":
		reply(conn, "PONG\x00")
	case "zINSTREAM\x00":
		var content bytes.Buffer
		for {
			var hdr [4]byte
			if _, err := io.ReadFull(reader, hdr[:]); err != nil {
				return
			}
			n := binary.BigEndian.Uint32(hdr[:])
			if n == 0 {
				break
			}
			if _, err := io.CopyN(&content, reader, int64(n)); err != nil {
				return
			}
		}
		s.mu.Lock()
		s.scans++
		s.mu.Unlock()
		switch {
		case mode == Hang:
			_, _ = io.Copy(io.Discard, reader) //nolint:errcheck,gosec // hangs until the client gives up
		case mode == Error:
			reply(conn, "INSTREAM size limit exceeded. ERROR\x00")
		case bytes.Contains(content.Bytes(), []byte(EICAR)):
			reply(conn, "stream: Eicar-Test-Signature FOUND\x00")
		default:
			reply(conn, "stream: OK\x00")
		}
	}
}

// reply answers the client; a failed write shows as a client error.
func reply(c net.Conn, s string) {
	_, _ = c.Write([]byte(s)) //nolint:errcheck,gosec // test server: a failed write shows as a client error
}
