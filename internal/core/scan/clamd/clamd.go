// Package clamd is a ports.Scanner backed by ClamAV's clamd daemon over TCP
// (CONCORD_SCAN_DRIVER=clamd, CONCORD_CLAMD_ADDR). Content is streamed with
// the INSTREAM command in bounded chunks. Every failure fails closed: an
// unreachable or misbehaving daemon is ErrUnavailable, content above the size
// limit is ErrInvalid, and nothing is ever reported clean without an explicit
// "OK" reply.
package clamd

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

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the driver name.
const Name = "clamd"

// Defaults.
const (
	DefaultTimeout   = 30 * time.Second
	DefaultMaxBytes  = 26214400
	DefaultChunkSize = 64 << 10
	maxReplyBytes    = 4096
	maxSignatureLen  = 128
)

// Config configures the client.
type Config struct {
	// Addr is the clamd host:port.
	Addr string
	// Timeout bounds one scan (dial, upload and verdict).
	Timeout time.Duration
	// MaxBytes is the largest content accepted; it should not exceed clamd's
	// StreamMaxLength.
	MaxBytes int64
	// ChunkSize is the INSTREAM chunk size.
	ChunkSize int
}

// Scanner talks to clamd. It is safe for concurrent use; each scan opens its
// own connection.
type Scanner struct {
	cfg    Config
	dialer net.Dialer
}

var (
	_ ports.Scanner = (*Scanner)(nil)
	_ ports.Pinger  = (*Scanner)(nil)
)

// New validates cfg and returns a scanner.
func New(cfg Config) (*Scanner, error) {
	if _, _, err := net.SplitHostPort(cfg.Addr); err != nil {
		return nil, model.Invalid("clamd_addr", "must be host:port")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultMaxBytes
	}
	if cfg.ChunkSize <= 0 {
		cfg.ChunkSize = DefaultChunkSize
	}
	return &Scanner{cfg: cfg, dialer: net.Dialer{Timeout: cfg.Timeout}}, nil
}

// closeQuietly closes c; the error is irrelevant once a scan has finished
// or failed.
func closeQuietly(c io.Closer) {
	if err := c.Close(); err != nil {
		return
	}
}

func unavailable(op string, err error) error {
	return fmt.Errorf("clamd %s: %w: %w", op, model.ErrUnavailable, err)
}

func (s *Scanner) dial(ctx context.Context) (net.Conn, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	conn, err := s.dialer.DialContext(ctx, "tcp", s.cfg.Addr)
	if err != nil {
		cancel()
		return nil, nil, unavailable("dial", err)
	}
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		cancel()
		closeQuietly(conn)
		return nil, nil, unavailable("deadline", err)
	}
	stop := context.AfterFunc(ctx, func() { closeQuietly(conn) })
	return conn, func() { stop(); cancel(); closeQuietly(conn) }, nil
}

// Ping sends PING and expects PONG.
func (s *Scanner) Ping(ctx context.Context) error {
	conn, done, err := s.dial(ctx)
	if err != nil {
		return err
	}
	defer done()
	if _, err := conn.Write([]byte("zPING\x00")); err != nil {
		return unavailable("ping", err)
	}
	reply, err := readReply(conn)
	if err != nil {
		return unavailable("ping", err)
	}
	if reply != "PONG" {
		return unavailable("ping", errors.New("unexpected reply"))
	}
	return nil
}

// Scan implements ports.Scanner.
func (s *Scanner) Scan(ctx context.Context, r io.Reader) (ports.ScanResult, error) {
	conn, done, err := s.dial(ctx)
	if err != nil {
		return ports.ScanResult{}, err
	}
	defer done()
	w := bufio.NewWriterSize(conn, s.cfg.ChunkSize+4)
	if _, err := w.WriteString("zINSTREAM\x00"); err != nil {
		return ports.ScanResult{}, unavailable("write", err)
	}
	if err := s.stream(w, r); err != nil {
		return ports.ScanResult{}, err
	}
	if err := w.Flush(); err != nil {
		return ports.ScanResult{}, unavailable("write", err)
	}
	reply, err := readReply(conn)
	if err != nil {
		return ports.ScanResult{}, unavailable("read", err)
	}
	return parseReply(reply)
}

// stream writes r as INSTREAM chunks followed by the zero-length terminator.
func (s *Scanner) stream(writer *bufio.Writer, r io.Reader) error {
	buf := make([]byte, s.cfg.ChunkSize)
	var total int64
	var hdr [4]byte
	for {
		n, rerr := io.ReadFull(r, buf)
		if n > 0 {
			total += int64(n)
			if total > s.cfg.MaxBytes {
				return fmt.Errorf("clamd: content exceeds %d bytes: %w", s.cfg.MaxBytes, model.ErrInvalid)
			}
			binary.BigEndian.PutUint32(hdr[:], uint32(n)) //nolint:gosec // G115: n <= ChunkSize
			if _, err := writer.Write(hdr[:]); err != nil {
				return unavailable("write", err)
			}
			if _, err := writer.Write(buf[:n]); err != nil {
				return unavailable("write", err)
			}
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
		if rerr != nil {
			return fmt.Errorf("clamd: reading content: %w", rerr)
		}
	}
	binary.BigEndian.PutUint32(hdr[:], 0)
	if _, err := writer.Write(hdr[:]); err != nil {
		return unavailable("write", err)
	}
	return nil
}

// readReply reads one NUL-terminated reply (bounded).
func readReply(conn io.Reader) (string, error) {
	br := bufio.NewReader(io.LimitReader(conn, maxReplyBytes))
	line, err := br.ReadBytes(0)
	if err != nil && (!errors.Is(err, io.EOF) || len(line) == 0) {
		return "", fmt.Errorf("reading reply: %w", err)
	}
	return string(bytes.TrimSpace(bytes.TrimRight(line, "\x00"))), nil
}

// parseReply interprets "stream: OK", "stream: <sig> FOUND" and
// "<text> ERROR".
func parseReply(reply string) (ports.ScanResult, error) {
	body, stream := strings.CutPrefix(reply, "stream: ")
	switch {
	case stream && body == "OK":
		return ports.ScanResult{Clean: true}, nil
	case stream && strings.HasSuffix(body, " FOUND"):
		sig := sanitize(strings.TrimSuffix(body, " FOUND"))
		return ports.ScanResult{Clean: false, Signature: sig}, nil
	case strings.Contains(body, "size limit exceeded"):
		return ports.ScanResult{}, fmt.Errorf("clamd: stream size limit exceeded: %w", model.ErrInvalid)
	default:
		return ports.ScanResult{}, unavailable("verdict", errors.New("unexpected reply"))
	}
}

func sanitize(sig string) string {
	out := make([]byte, 0, len(sig))
	for i := 0; i < len(sig) && len(out) < maxSignatureLen; i++ {
		c := sig[i]
		if c < 0x21 || c > 0x7e {
			c = '_'
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return "unknown"
	}
	return string(out)
}
