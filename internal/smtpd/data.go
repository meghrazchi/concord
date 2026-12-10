package smtpd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

const (
	// ChunkSize is the largest message chunk sent per SubmitMessage frame
	// (proto/concord/core/v1/message.proto).
	ChunkSize = 1 << 20
	// readSize bounds a single read from the client so the DATA deadline
	// slides with progress.
	readSize = 64 << 10
	// maxControlValue caps the length of X-Concord-Idempotency-Key (and of a
	// Message-ID used in its place).
	maxControlValue = 255
)

// lineChecker enforces CRLF-only line endings over a byte stream that arrives
// in arbitrary pieces: every CR must be followed by LF and every LF preceded
// by CR. Bare CR or LF is the basis of SMTP smuggling, so it is refused
// rather than repaired.
type lineChecker struct {
	prevCR bool
}

// check consumes p and reports errBareLineEnd at the first bare CR or LF.
func (c *lineChecker) check(chunk []byte) error {
	for len(chunk) > 0 {
		if c.prevCR {
			if chunk[0] != '\n' {
				return errBareLineEnd
			}
			c.prevCR = false
			chunk = chunk[1:]
			continue
		}
		i := bytes.IndexAny(chunk, "\r\n")
		if i < 0 {
			return nil
		}
		if chunk[i] == '\n' {
			return errBareLineEnd
		}
		c.prevCR = true
		chunk = chunk[i+1:]
	}
	return nil
}

// finish reports errBareLineEnd when the stream ended on a lone CR.
func (c *lineChecker) finish() error {
	if c.prevCR {
		return errBareLineEnd
	}
	return nil
}

// checkedReader passes bytes through a lineChecker.
type checkedReader struct {
	r  io.Reader
	lc lineChecker
}

func (c *checkedReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if cerr := c.lc.check(p[:n]); cerr != nil {
		return 0, cerr
	}
	if errors.Is(err, io.EOF) {
		if ferr := c.lc.finish(); ferr != nil {
			return 0, ferr
		}
	}
	return n, err //nolint:wrapcheck // io.Reader contract: io.EOF must pass through unwrapped
}

// readDeadliner is the part of net.Conn the DATA reader needs.
type readDeadliner interface {
	SetReadDeadline(t time.Time) error
}

// deadlineReader extends the connection's read deadline before every read,
// so a DATA transfer may continue while it keeps making progress, but never
// past until (when set): a client trickling a byte per timeout cannot hold
// the connection indefinitely.
type deadlineReader struct {
	r       io.Reader
	conn    readDeadliner
	timeout time.Duration
	until   time.Time
	eof     bool // the end of the message was read
}

func (d *deadlineReader) Read(p []byte) (int, error) {
	if err := d.conn.SetReadDeadline(earliest(time.Now().Add(d.timeout), d.until)); err != nil {
		return 0, err //nolint:wrapcheck // surfaced as a temporary failure by errorReply
	}
	n, err := d.r.Read(p)
	if errors.Is(err, io.EOF) {
		d.eof = true
	}
	return n, err //nolint:wrapcheck // io.Reader contract: io.EOF must pass through unwrapped
}

// fill reads into buf until it is full or the reader reports io.EOF. Every
// other error, including io.ErrUnexpectedEOF from a dropped connection, is
// returned so that a truncated message is never submitted.
func fill(r io.Reader, buf []byte) (n int, eof bool, err error) {
	for n < len(buf) {
		m, err := r.Read(buf[n:min(len(buf), n+readSize)])
		n += m
		if errors.Is(err, io.EOF) {
			return n, true, nil
		}
		if err != nil {
			return n, false, fmt.Errorf("smtpd: read data: %w", err)
		}
	}
	return n, false, nil
}

// controls are the X-Concord-* header values that map to the envelope.
type controls struct {
	stream         corev1.Stream
	idempotencyKey string
}

// parseControls reads the control headers from the start of a message. head
// holds the first bytes of the message; complete reports that head is the
// whole message. The header section must end inside head.
func parseControls(head []byte, complete bool) (controls, error) {
	end, err := headerEnd(head, complete)
	if err != nil {
		return controls{}, err
	}
	fields := controlFields{values: map[string]string{}}
	for line := range bytes.SplitSeq(head[:end], []byte("\r\n")) {
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
			fields.fold(line)
			continue
		}
		fields.flush()
		k, v, ok := bytes.Cut(line, []byte(":"))
		if !ok {
			continue
		}
		fields.start(strings.ToLower(string(bytes.TrimRight(k, " \t"))), v)
	}
	fields.flush()
	if fields.repeated {
		return controls{}, errBadControl
	}
	return controlsFrom(fields.values)
}

// controlFields collects the control headers (and Message-ID) of a header
// section, unfolding continuation lines.
type controlFields struct {
	values   map[string]string
	repeated bool // an X-Concord-* header occurs more than once
	name     string
	value    strings.Builder
}

// start begins a header line; only the fields of interest are collected.
func (f *controlFields) start(name string, value []byte) {
	switch name {
	case "x-concord-stream", "x-concord-idempotency-key", "message-id":
		f.name = name
		f.value.Write(value)
	}
}

// fold appends a continuation line to the current field.
func (f *controlFields) fold(line []byte) {
	if f.name != "" {
		f.value.Write(line)
	}
}

// flush stores the current field. A repeated control header is ambiguous
// (another parser could pick the other value than the envelope carries), so
// it is refused; a repeated Message-ID is not used as idempotency key.
func (f *controlFields) flush() {
	if f.name != "" {
		if _, seen := f.values[f.name]; seen {
			f.repeated = f.repeated || f.name != "message-id"
			f.values[f.name] = ""
		} else {
			f.values[f.name] = strings.TrimSpace(f.value.String())
		}
	}
	f.name = ""
	f.value.Reset()
}

// headerEnd returns the length of the header section at the start of head,
// including the CRLF of its last line.
func headerEnd(head []byte, complete bool) (int, error) {
	switch i := bytes.Index(head, []byte("\r\n\r\n")); {
	case bytes.HasPrefix(head, []byte("\r\n")):
		return 0, nil
	case i >= 0:
		return i + 2, nil
	case complete:
		return len(head), nil
	default:
		return 0, errHeaderSize
	}
}

func controlsFrom(fields map[string]string) (controls, error) {
	var parsed controls
	switch strings.ToLower(fields["x-concord-stream"]) {
	case "":
		parsed.stream = corev1.Stream_STREAM_UNSPECIFIED
	case "transactional":
		parsed.stream = corev1.Stream_STREAM_TRANSACTIONAL
	case "marketing":
		parsed.stream = corev1.Stream_STREAM_MARKETING
	default:
		return controls{}, errBadControl
	}
	if key, ok := fields["x-concord-idempotency-key"]; ok {
		if !validControlValue(key) {
			return controls{}, errBadControl
		}
		parsed.idempotencyKey = key
	} else if id := fields["message-id"]; validControlValue(id) {
		parsed.idempotencyKey = id
	}
	return parsed, nil
}

// validControlValue accepts 1-255 visible ASCII characters.
func validControlValue(s string) bool {
	if s == "" || len(s) > maxControlValue {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// MessageSubmitter is the part of corev1connect.MessageServiceClient the
// server uses.
type MessageSubmitter interface {
	SubmitMessage(ctx context.Context) *connect.ClientStreamForClient[corev1.SubmitMessageRequest, corev1.SubmitMessageResponse]
}

// upstream is the client stream that carries one message to the core: the
// envelope frame, then chunks, then the end of the stream.
type upstream interface {
	// sendEnvelope sends the first frame.
	sendEnvelope(env *corev1.SubmitEnvelope) error
	// sendChunk sends the next chunk of message bytes.
	sendChunk(chunk []byte) error
	// closeAndReceive ends the stream and returns the core's response.
	closeAndReceive() (*corev1.SubmitMessageResponse, error)
}

// openUpstream starts a stream to the core under ctx.
type openUpstream func(ctx context.Context) upstream

// submitUpstream is SubmitMessage: submission on ports 465 and 587, which
// presents the authenticated key.
type submitUpstream struct {
	stream *connect.ClientStreamForClient[corev1.SubmitMessageRequest, corev1.SubmitMessageResponse]
}

func (s *Server) openSubmit(key string) openUpstream {
	return func(ctx context.Context) upstream {
		stream := s.messages.SubmitMessage(ctx)
		authn.SetBearerToken(stream.RequestHeader(), key)
		return submitUpstream{stream: stream}
	}
}

func (u submitUpstream) sendEnvelope(env *corev1.SubmitEnvelope) error {
	return u.stream.Send(&corev1.SubmitMessageRequest{Frame: &corev1.SubmitMessageRequest_Envelope{Envelope: env}}) //nolint:wrapcheck // the Connect error carries the core reason
}

func (u submitUpstream) sendChunk(chunk []byte) error {
	return u.stream.Send(&corev1.SubmitMessageRequest{Frame: &corev1.SubmitMessageRequest_Chunk{Chunk: chunk}}) //nolint:wrapcheck // as above
}

func (u submitUpstream) closeAndReceive() (*corev1.SubmitMessageResponse, error) {
	resp, err := u.stream.CloseAndReceive()
	if err != nil {
		return nil, err //nolint:wrapcheck // the Connect error carries the core reason for errorReply
	}
	return resp.Msg, nil
}

// submit streams one message to the core: the envelope frame, then chunks of
// at most ChunkSize bytes. Only one chunk is held in memory at a time. A
// local failure (bare line ending, size limit, client I/O) cancels the call
// without closing the stream, so the core never sees a clean end of a
// partial message.
func (s *Server) submit(ctx context.Context, open openUpstream, env *corev1.SubmitEnvelope, r io.Reader) (*corev1.SubmitMessageResponse, error) {
	buf := s.getBuffer()
	defer s.putBuffer(buf)
	checked := &checkedReader{r: r}
	n, eof, err := fill(checked, buf)
	if err != nil {
		return nil, err
	}
	ctl, err := parseControls(buf[:n], eof)
	if err != nil {
		return nil, err
	}
	env.Stream, env.IdempotencyKey = ctl.stream, ctl.idempotencyKey

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream := open(ctx)
	if err := stream.sendEnvelope(env); err != nil {
		return stream.closeAndReceive()
	}
	for {
		if n > 0 {
			if err := stream.sendChunk(buf[:n]); err != nil {
				return stream.closeAndReceive()
			}
		}
		if eof {
			return stream.closeAndReceive()
		}
		if n, eof, err = fill(checked, buf); err != nil {
			// Cancel without closing the request: closing would send a clean
			// end of stream that can race the cancellation. A canceled
			// request ends in a stream reset, and the transport releases the
			// request body itself.
			cancel()
			return nil, err
		}
	}
}

func (s *Server) getBuffer() []byte {
	if b, ok := s.bufs.Get().(*[]byte); ok {
		return *b
	}
	return make([]byte, ChunkSize)
}

func (s *Server) putBuffer(b []byte) { s.bufs.Put(&b) }
