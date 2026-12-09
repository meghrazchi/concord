package clamd_test

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/scan/clamd"
)

// fakeClamd speaks the INSTREAM protocol: content containing "EICAR" is
// infected; reply overrides the verdict when set.
type fakeClamd struct {
	addr   string
	mu     sync.Mutex
	chunks []int
	reply  string
	hang   bool
}

func startClamd(t *testing.T, daemon *fakeClamd) *fakeClamd {
	t.Helper()
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	daemon.addr = l.Addr().String()
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go daemon.handle(conn)
		}
	}()
	return daemon
}

func (f *fakeClamd) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	cmd, err := reader.ReadString(0)
	if err != nil {
		return
	}
	f.mu.Lock()
	reply, hang := f.reply, f.hang
	f.mu.Unlock()
	if hang {
		_, _ = io.Copy(io.Discard, reader)
		return
	}
	switch cmd {
	case "zPING\x00":
		if reply == "" {
			reply = "PONG"
		}
		_, _ = conn.Write([]byte(reply + "\x00"))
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
			f.mu.Lock()
			f.chunks = append(f.chunks, int(n))
			f.mu.Unlock()
			if _, err := io.CopyN(&content, reader, int64(n)); err != nil {
				return
			}
		}
		if reply == "" {
			reply = "stream: OK"
			if strings.Contains(content.String(), "EICAR") {
				reply = "stream: Eicar-Test-Signature FOUND"
			}
		}
		_, _ = conn.Write([]byte(reply + "\x00"))
	}
}

func newScanner(t *testing.T, addr string, maxBytes int64) *clamd.Scanner {
	t.Helper()
	s, err := clamd.New(clamd.Config{Addr: addr, Timeout: 2 * time.Second, MaxBytes: maxBytes, ChunkSize: 4})
	require.NoError(t, err)
	return s
}

func TestScanVerdicts(t *testing.T) {
	t.Parallel()
	f := startClamd(t, &fakeClamd{})
	scanner := newScanner(t, f.addr, 1024)

	res, err := scanner.Scan(t.Context(), strings.NewReader("hello world"))
	require.NoError(t, err)
	assert.True(t, res.Clean)
	f.mu.Lock()
	assert.Equal(t, []int{4, 4, 3}, f.chunks)
	f.mu.Unlock()

	res, err = scanner.Scan(t.Context(), strings.NewReader("xx EICAR xx"))
	require.NoError(t, err)
	assert.False(t, res.Clean)
	assert.Equal(t, "Eicar-Test-Signature", res.Signature)

	res, err = scanner.Scan(t.Context(), strings.NewReader(""))
	require.NoError(t, err)
	assert.True(t, res.Clean)
}

func TestReplies(t *testing.T) {
	t.Parallel()
	cases := []struct {
		reply string
		err   error
		sig   string
	}{
		{"stream: \x01bad sig FOUND", nil, "_bad_sig"},
		{"stream:  FOUND", nil, "unknown"},
		{"INSTREAM size limit exceeded. ERROR", model.ErrInvalid, ""},
		{"stream: lstat() failed. ERROR", model.ErrUnavailable, ""},
		{"", model.ErrUnavailable, ""}, // connection closed without a reply
	}
	for _, tc := range cases {
		t.Run(tc.reply, func(t *testing.T) {
			t.Parallel()
			f := &fakeClamd{reply: tc.reply}
			if tc.reply == "" {
				f.hang = true
			}
			startClamd(t, f)
			s, err := clamd.New(clamd.Config{Addr: f.addr, Timeout: 500 * time.Millisecond})
			require.NoError(t, err)
			res, err := s.Scan(t.Context(), strings.NewReader("data"))
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			assert.False(t, res.Clean)
			assert.Equal(t, tc.sig, res.Signature)
		})
	}
}

func TestSizeLimitFailsClosed(t *testing.T) {
	t.Parallel()
	f := startClamd(t, &fakeClamd{})
	_, err := newScanner(t, f.addr, 8).Scan(t.Context(), strings.NewReader("123456789"))
	require.ErrorIs(t, err, model.ErrInvalid)
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestReadError(t *testing.T) {
	t.Parallel()
	f := startClamd(t, &fakeClamd{})
	_, err := newScanner(t, f.addr, 8).Scan(t.Context(), failingReader{})
	require.Error(t, err)
}

func TestUnreachable(t *testing.T) {
	t.Parallel()
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	s := newScanner(t, addr, 8)
	_, err = s.Scan(t.Context(), strings.NewReader("x"))
	require.ErrorIs(t, err, model.ErrUnavailable)
	require.ErrorIs(t, s.Ping(t.Context()), model.ErrUnavailable)
}

func TestPing(t *testing.T) {
	t.Parallel()
	f := startClamd(t, &fakeClamd{})
	require.NoError(t, newScanner(t, f.addr, 8).Ping(t.Context()))

	bad := startClamd(t, &fakeClamd{reply: "NOPE"})
	require.ErrorIs(t, newScanner(t, bad.addr, 8).Ping(t.Context()), model.ErrUnavailable)

	hang := startClamd(t, &fakeClamd{hang: true})
	s, err := clamd.New(clamd.Config{Addr: hang.addr, Timeout: 200 * time.Millisecond})
	require.NoError(t, err)
	require.ErrorIs(t, s.Ping(t.Context()), model.ErrUnavailable)
}

func TestNewValidation(t *testing.T) {
	t.Parallel()
	_, err := clamd.New(clamd.Config{Addr: "clamd"})
	require.ErrorIs(t, err, model.ErrInvalid)
}
