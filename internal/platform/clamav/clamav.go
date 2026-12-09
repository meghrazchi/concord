// Package clamav is a small client of ClamAV's clamd daemon over TCP: the
// INSTREAM scan and PING commands (clamd(8), "z"-prefixed, NUL-terminated
// commands). It holds only the protocol, so every service can scan without
// importing the Mail Core's scanner driver.
//
// Every failure fails closed: a daemon that cannot be reached, times out,
// answers with an error or anything other than an explicit "OK" or
// "<signature> FOUND" is ErrUnavailable, and content above MaxBytes is
// ErrTooLarge. Nothing is ever reported clean without clamd's "OK".
package clamav

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

// Defaults.
const (
	// DefaultTimeout bounds one scan: dial, upload and verdict.
	DefaultTimeout = 30 * time.Second
	// DefaultMaxBytes is the largest content scanned (clamd's default
	// StreamMaxLength is 25 MiB).
	DefaultMaxBytes = 25 << 20
	// DefaultChunkSize is the INSTREAM chunk size.
	DefaultChunkSize = 64 << 10
	// maxReplyBytes bounds a clamd reply.
	maxReplyBytes = 4096
	// maxSignatureLen bounds a reported signature name.
	maxSignatureLen = 128
)

var (
	// ErrUnavailable is matched (errors.Is) by every failure to obtain a
	// verdict; callers must treat it as "not scanned".
	ErrUnavailable = errors.New("clamav: scanner unavailable")
	// ErrTooLarge is returned for content above Client.MaxBytes.
	ErrTooLarge = errors.New("clamav: content exceeds the scan limit")
)

// Verdict is the result of a scan.
type Verdict struct {
	// Infected reports that clamd found a signature.
	Infected bool
	// Signature is the signature name (bounded, printable ASCII), for
	// example "Eicar-Test-Signature".
	Signature string
}

// Client talks to clamd. The zero value of every field but Addr selects
// its default. A Client is safe for concurrent use; each call opens its own
// connection.
type Client struct {
	// Addr is clamd's host:port.
	Addr string
	// Timeout bounds one call (default DefaultTimeout).
	Timeout time.Duration
	// MaxBytes is the largest content scanned (default DefaultMaxBytes).
	MaxBytes int64
	// ChunkSize is the INSTREAM chunk size (default DefaultChunkSize).
	ChunkSize int
	// Dialer dials clamd; nil uses a net.Dialer.
	Dialer interface {
		DialContext(ctx context.Context, network, address string) (net.Conn, error)
	}
}

func (c *Client) timeout() time.Duration {
	if c.Timeout <= 0 {
		return DefaultTimeout
	}
	return c.Timeout
}

func (c *Client) maxBytes() int64 {
	if c.MaxBytes <= 0 {
		return DefaultMaxBytes
	}
	return c.MaxBytes
}

func (c *Client) chunkSize() int {
	if c.ChunkSize <= 0 {
		return DefaultChunkSize
	}
	return c.ChunkSize
}

func unavailable(what string, err error) error {
	if err == nil {
		return fmt.Errorf("%w: %s", ErrUnavailable, what)
	}
	return fmt.Errorf("%w: %s: %w", ErrUnavailable, what, err)
}

// dial opens a connection with the call's deadline.
func (c *Client) dial(ctx context.Context) (net.Conn, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout())
	var d interface {
		DialContext(ctx context.Context, network, address string) (net.Conn, error)
	} = &net.Dialer{}
	if c.Dialer != nil {
		d = c.Dialer
	}
	conn, err := d.DialContext(ctx, "tcp", c.Addr)
	if err != nil {
		cancel()
		return nil, nil, unavailable("dial", err)
	}
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		cancel()
		_ = conn.Close() //nolint:gosec // the deadline error is reported
		return nil, nil, unavailable("set deadline", err)
	}
	// Closing the connection when ctx ends unblocks a pending read or write.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() }) //nolint:gosec // best effort
	return conn, func() { stop(); cancel(); _ = conn.Close() }, nil
}

// Ping checks that clamd answers PONG.
func (c *Client) Ping(ctx context.Context) error {
	conn, done, err := c.dial(ctx)
	if err != nil {
		return err
	}
	defer done()
	if _, err := conn.Write([]byte("zPING\x00")); err != nil {
		return unavailable("write", err)
	}
	reply, err := readReply(conn)
	if err != nil {
		return err
	}
	if reply != "PONG" {
		return unavailable("unexpected ping reply", nil)
	}
	return nil
}

// Scan streams r to clamd and returns its verdict. Content above MaxBytes
// is ErrTooLarge (nothing is reported clean); every other failure is
// ErrUnavailable.
func (c *Client) Scan(ctx context.Context, r io.Reader) (Verdict, error) {
	conn, done, err := c.dial(ctx)
	if err != nil {
		return Verdict{}, err
	}
	defer done()
	w := bufio.NewWriterSize(conn, c.chunkSize()+4)
	if _, err := w.WriteString("zINSTREAM\x00"); err != nil {
		return Verdict{}, unavailable("write", err)
	}
	if err := c.stream(w, r); err != nil {
		return Verdict{}, err
	}
	if _, err := w.Write([]byte{0, 0, 0, 0}); err != nil {
		return Verdict{}, unavailable("write", err)
	}
	if err := w.Flush(); err != nil {
		return Verdict{}, unavailable("write", err)
	}
	reply, err := readReply(conn)
	if err != nil {
		return Verdict{}, err
	}
	return ParseReply(reply)
}

// stream writes r as INSTREAM chunks, without the terminating chunk.
func (c *Client) stream(writer *bufio.Writer, r io.Reader) error {
	buf := make([]byte, c.chunkSize())
	var total int64
	var hdr [4]byte
	for {
		n, rerr := io.ReadFull(r, buf)
		if n > 0 {
			total += int64(n)
			if total > c.maxBytes() {
				return ErrTooLarge
			}
			binary.BigEndian.PutUint32(hdr[:], uint32(n)) //nolint:gosec // G115: n <= chunk size
			if _, err := writer.Write(hdr[:]); err != nil {
				return unavailable("write", err)
			}
			if _, err := writer.Write(buf[:n]); err != nil {
				return unavailable("write", err)
			}
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			return nil
		}
		if rerr != nil {
			return fmt.Errorf("clamav: reading content: %w", rerr)
		}
	}
}

// readReply reads one NUL- or newline-terminated reply of at most
// maxReplyBytes.
func readReply(conn io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(conn, maxReplyBytes+1))
	if len(data) > maxReplyBytes {
		return "", unavailable("reply too long", nil)
	}
	if i := bytes.IndexAny(data, "\x00\n"); i >= 0 {
		return string(data[:i]), nil
	}
	if err != nil {
		return "", unavailable("read", err)
	}
	if len(data) == 0 {
		return "", unavailable("empty reply", nil)
	}
	return string(data), nil
}

// ParseReply interprets an INSTREAM reply: "stream: OK" is clean,
// "stream: <signature> FOUND" is infected, anything else (including
// "... ERROR") is ErrUnavailable.
func ParseReply(reply string) (Verdict, error) {
	reply = strings.TrimSpace(reply)
	body, ok := strings.CutPrefix(reply, "stream: ")
	if !ok {
		return Verdict{}, unavailable("unexpected reply", nil)
	}
	if body == "OK" {
		return Verdict{}, nil
	}
	sig, found := strings.CutSuffix(body, " FOUND")
	if !found || sig == "" {
		return Verdict{}, unavailable("scan error", nil)
	}
	return Verdict{Infected: true, Signature: cleanSignature(sig)}, nil
}

// cleanSignature keeps printable ASCII and bounds the length.
func cleanSignature(s string) string {
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < maxSignatureLen; i++ {
		if c := s[i]; c > 0x20 && c < 0x7f {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}
