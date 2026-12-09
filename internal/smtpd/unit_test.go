package smtpd

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"connectrpc.com/connect"
	"github.com/emersion/go-smtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/health"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/platform/server"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/platform/telemetry"
)

func TestLineChecker(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		pieces []string
		ok     bool
	}{
		{"empty", nil, true},
		{"crlf lines", []string{"a\r\nb\r\n"}, true},
		{"crlf split across pieces", []string{"a\r", "\nb\r\n"}, true},
		{"no line ending", []string{"abc"}, true},
		{"bare lf", []string{"a\nb"}, false},
		{"bare cr", []string{"a\rb"}, false},
		{"cr then cr", []string{"a\r\r\n"}, false},
		{"cr at end of piece then text", []string{"a\r", "b"}, false},
		{"trailing cr", []string{"a\r"}, false},
		{"lf first", []string{"\n"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var lc lineChecker
			var err error
			for _, p := range tt.pieces {
				if err = lc.check([]byte(p)); err != nil {
					break
				}
			}
			if err == nil {
				err = lc.finish()
			}
			if tt.ok {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, errBareLineEnd)
			}
		})
	}
}

func TestCheckedReaderRejectsTrailingCR(t *testing.T) {
	t.Parallel()
	_, err := io.ReadAll(&checkedReader{r: strings.NewReader("ok\r\nbad\r")})
	require.ErrorIs(t, err, errBareLineEnd)
	b, err := io.ReadAll(&checkedReader{r: strings.NewReader("ok\r\n")})
	require.NoError(t, err)
	assert.Equal(t, "ok\r\n", string(b))
}

type failingDeadline struct{}

func (failingDeadline) SetReadDeadline(time.Time) error { return errors.New("closed") }

func TestDeadlineReaderAndFill(t *testing.T) {
	t.Parallel()
	_, err := (&deadlineReader{r: strings.NewReader("x"), conn: failingDeadline{}, timeout: time.Second}).Read(make([]byte, 1))
	require.Error(t, err)

	// The absolute deadline caps the sliding one.
	rec := &deadlineRecorder{}
	until := time.Now().Add(time.Second)
	_, err = (&deadlineReader{r: strings.NewReader("x"), conn: rec, timeout: time.Hour, until: until}).Read(make([]byte, 1))
	require.NoError(t, err)
	assert.Equal(t, until, rec.last)

	// A dropped connection (io.ErrUnexpectedEOF) is an error, not an end.
	_, _, err = fill(iotest.DataErrReader(io.MultiReader(strings.NewReader("abc"), iotest.ErrReader(io.ErrUnexpectedEOF))), make([]byte, 16))
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)

	n, eof, err := fill(strings.NewReader("abc"), make([]byte, 16))
	require.NoError(t, err)
	assert.True(t, eof)
	assert.Equal(t, 3, n)
}

func TestParseControls(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		head     string
		complete bool
		want     controls
		err      error
	}{
		{"no header section", "\r\nbody", true, controls{}, nil},
		{"incomplete header section", "Subject: x\r\n", false, controls{}, errHeaderSize},
		{"continuation without a header", " folded\r\nSubject: x\r\n\r\n", true, controls{}, nil},
		{"line without colon ignored", "garbage\r\nX-Concord-Stream: marketing\r\n\r\n", true, controls{stream: corev1.Stream_STREAM_MARKETING}, nil},
		{"repeated stream refused", "X-Concord-Stream: marketing\r\nX-Concord-Stream: transactional\r\n\r\n", true, controls{}, errBadControl},
		{"repeated key refused", "X-Concord-Idempotency-Key: a\r\nx-concord-idempotency-key: a\r\n\r\n", true, controls{}, errBadControl},
		{"repeated message-id not used", "Message-ID: <a@b>\r\nMessage-ID: <c@d>\r\n\r\n", true, controls{}, nil},
		{"name with trailing space", "X-Concord-Idempotency-Key : k\r\n\r\n", true, controls{idempotencyKey: "k"}, nil},
		{"oversized message-id ignored", "Message-ID: <" + strings.Repeat("a", 300) + ">\r\n\r\n", true, controls{}, nil},
		{"empty idempotency key refused", "X-Concord-Idempotency-Key:\r\n\r\n", true, controls{}, errBadControl},
		{"non-ascii key refused", "X-Concord-Idempotency-Key: k\xc3\xa9\r\n\r\n", true, controls{}, errBadControl},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseControls([]byte(tt.head), tt.complete)
			if tt.err != nil {
				require.ErrorIs(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestReplyForEveryReason(t *testing.T) {
	t.Parallel()
	for _, info := range reason.All() {
		r := ReplyFor(info.Reason, nil)
		assert.Contains(t, []int{4, 5}, r.Code/100, info.Reason)
		assert.NotEqual(t, smtp.EnhancedCodeNotSet, r.EnhancedCode, info.Reason)
		assert.Equal(t, r.Code/100, r.EnhancedCode[0], info.Reason)
	}
	tests := []struct {
		name string
		r    reason.Reason
		md   map[string]string
		code int
		enh  smtp.EnhancedCode
		text string
	}{
		{"unauthenticated", reason.Unauthenticated, nil, 535, smtp.EnhancedCode{5, 7, 8}, "Authentication credentials invalid"},
		{"scope", reason.UnauthorizedScope, nil, 550, smtp.EnhancedCode{5, 7, 1}, "Key is not allowed to send this message"},
		{"not aligned", reason.DomainNotAligned, nil, 550, smtp.EnhancedCode{5, 7, 1}, "Sender address is not allowed for this key"},
		{"suppressed", reason.Suppressed, nil, 550, smtp.EnhancedCode{5, 1, 1}, "Recipient is suppressed"},
		{"quota", reason.QuotaExceeded, map[string]string{"retry_after": "60"}, 452, smtp.EnhancedCode{4, 7, 1}, "Sending quota exceeded, try again later (retry after 60 seconds)"},
		{"retry_after not a number", reason.RateLimited, map[string]string{"retry_after": "soon"}, 452, smtp.EnhancedCode{4, 7, 1}, "Rate limit exceeded, try again later"},
		{"retry_after too large", reason.RateLimited, map[string]string{"retry_after": "999999"}, 452, smtp.EnhancedCode{4, 7, 1}, "Rate limit exceeded, try again later"},
		{"unavailable", reason.Unavailable, nil, 451, smtp.EnhancedCode{4, 3, 0}, "Temporary failure, try again later"},
		{"content", reason.ContentRejected, nil, 550, smtp.EnhancedCode{5, 6, 0}, "Message content rejected"},
		{"malware", reason.MalwareDetected, map[string]string{"retry_after": "5"}, 554, smtp.EnhancedCode{5, 7, 1}, "Message rejected: malware detected"},
		{"table fallback", reason.NotFound, nil, 554, smtp.EnhancedCode{5, 0, 0}, "Transaction failed"},
		{"unknown reason", reason.Reason("NOPE"), nil, 451, smtp.EnhancedCode{4, 3, 0}, "Temporary failure, try again later"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := ReplyFor(tt.r, tt.md)
			assert.Equal(t, tt.code, r.Code)
			assert.Equal(t, tt.enh, r.EnhancedCode)
			assert.Equal(t, tt.text, r.Message)
		})
	}
	// The table is never mutated through a returned reply.
	ReplyFor(reason.RateLimited, nil).Message = "changed"
	assert.Equal(t, "Rate limit exceeded, try again later", ReplyFor(reason.RateLimited, nil).Message)
}

func TestErrorReply(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		code int
	}{
		{"smtp error", smtp.ErrDataTooLarge, 552},
		{"canceled", context.Canceled, 451},
		{"deadline", context.DeadlineExceeded, 451},
		{"plain error", errors.New("boom"), 451},
		{"connect error", connect.NewError(connect.CodeResourceExhausted, errors.New("x")), 452},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.code, errorReply(tt.err).Code)
		})
	}
}

func TestParseEnhanced(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want smtp.EnhancedCode
	}{
		{"5.7.1", smtp.EnhancedCode{5, 7, 1}},
		{"4.3.0", smtp.EnhancedCode{4, 3, 0}},
		{"5.7", smtp.EnhancedCodeNotSet},
		{"5.x.1", smtp.EnhancedCodeNotSet},
		{"5.1000.1", smtp.EnhancedCodeNotSet},
		{"", smtp.EnhancedCodeNotSet},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, parseEnhanced(tt.in))
		})
	}
}

func TestLockoutUnit(t *testing.T) {
	t.Parallel()
	clk := clock.NewManual(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	lockout := NewLockout(clk, 2, time.Minute, 2)

	assert.False(t, lockout.Locked("a"))
	assert.False(t, lockout.Fail("a"))
	assert.True(t, lockout.Fail("a"))
	assert.True(t, lockout.Fail("a"), "extra failures keep it locked")
	assert.True(t, lockout.Locked("a"))

	lockout.Fail("b")
	lockout.Fail("c") // capacity 2: the least recently failing client ("a") is evicted
	assert.Equal(t, 2, lockout.Len())
	assert.False(t, lockout.Locked("a"))

	lockout.Fail("b") // b becomes most recent; c is now the tail
	lockout.Fail("d") // evicts c
	assert.Equal(t, 2, lockout.Len())
	assert.True(t, lockout.Locked("b"))

	clk.Advance(time.Minute)
	assert.False(t, lockout.Locked("b"), "failures expire after the window")
	assert.Equal(t, 1, lockout.Len())
	clk.Advance(time.Minute)
	lockout.Fail("e")
	assert.Equal(t, 2, lockout.Len(), "expired entries are dropped on access only")
	assert.False(t, lockout.Locked("d"))
	assert.Equal(t, 1, lockout.Len())

	def := NewLockout(nil, 0, 0, 0)
	for range 4 {
		assert.False(t, def.Fail("x"))
	}
	assert.True(t, def.Fail("x"))
}

func TestLockoutReserve(t *testing.T) {
	t.Parallel()
	lockout := NewLockout(clock.NewManual(time.Unix(0, 0)), 5, time.Hour, 10)
	// A burst of parallel attempts never exceeds the limit.
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if lockout.Reserve("ip") {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	assert.Equal(t, int64(5), allowed.Load())
	assert.True(t, lockout.Locked("ip"))

	// Release takes an attempt back; releasing the last one forgets the key.
	lockout.Release("ip")
	assert.False(t, lockout.Locked("ip"))
	assert.True(t, lockout.Reserve("other"))
	lockout.Release("other")
	lockout.Release("other")
	assert.Equal(t, 1, lockout.Len())
}

func TestLockoutUnlinkMiddle(t *testing.T) {
	t.Parallel()
	l := NewLockout(clock.NewManual(time.Unix(0, 0)), 5, time.Hour, 10)
	l.Fail("a")
	l.Fail("b")
	l.Fail("c")
	l.Fail("b") // middle element moves to the front
	l.Fail("a") // tail moves to the front
	assert.Equal(t, 3, l.Len())
	assert.Equal(t, "a", l.head.key)
	assert.Equal(t, "c", l.tail.key)
}

type failingMeter struct{ noop.Meter }

var errMeter = errors.New("meter")

func (failingMeter) Int64UpDownCounter(string, ...metric.Int64UpDownCounterOption) (metric.Int64UpDownCounter, error) {
	return nil, errMeter
}

func (failingMeter) Int64Counter(string, ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	return nil, errMeter
}

func (failingMeter) Float64Histogram(string, ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	return nil, errMeter
}

func TestMetricsFallBackToNoop(t *testing.T) {
	t.Parallel()
	m := newMetrics(failingMeter{})
	m.session(1)
	m.auth("success")
	m.message(t.Context(), 250, time.Second)
	assert.NotNil(t, m.duration)
}

func TestNewValidatesOptions(t *testing.T) {
	t.Parallel()
	_, err := New(Options{Hostname: "bad host"})
	require.ErrorIs(t, err, ErrConfig)
	for _, want := range []string{"hostname", "listener", "TLS", "core clients"} {
		assert.Contains(t, err.Error(), want)
	}
}

func TestServerLifecycleErrors(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	require.NoError(t, h.srv.Ready(t.Context()))
	require.Error(t, h.srv.Start(t.Context()), "a server starts once")
	assert.Nil(t, h.srv.Addr("other"))

	// A second server cannot bind the same address; the first listener is
	// released on failure.
	srv, err := New(Options{
		Hostname: "smtp.test", SubmissionAddr: "127.0.0.1:0", SMTPSAddr: h.addr(ListenerSMTPS),
		TLSConfig: testTLSConfig(t), Credentials: h.srv.creds, Messages: h.srv.messages,
	})
	require.NoError(t, err)
	require.Error(t, srv.Ready(t.Context()), "not started")
	require.Error(t, srv.Start(t.Context()))
	require.NoError(t, srv.Shutdown(t.Context()), "shutting down an unstarted server is a no-op")
}

func TestOnlyOneListener(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.SubmissionAddr = "" })
	assert.Nil(t, h.srv.Addr(ListenerSubmission))
	assert.NotNil(t, h.srv.Addr(ListenerSMTPS))
}

func TestErrorLog(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	l := errorLog{log: slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	l.Printf("error handling %v: %s", "203.0.113.9:1234", "secret detail")
	l.Println("panic serving 203.0.113.9: boom")
	l.Println(42)
	l.Println()
	out := buf.String()
	assert.Equal(t, 3, strings.Count(out, "smtp connection error"))
	assert.Equal(t, 1, strings.Count(out, "smtp session panic"))
	assert.NotContains(t, out, "203.0.113.9")
	assert.NotContains(t, out, "secret detail")
}

func TestSessionGuards(t *testing.T) {
	t.Parallel()
	s := &session{srv: &Server{opts: Options{MaxMessagesPerConn: 1}}}
	require.ErrorIs(t, s.Rcpt("a@b.test", nil), errAuthRequired)
	require.ErrorIs(t, s.Data(strings.NewReader("")), errAuthRequired)
	s.key = "k"
	require.ErrorIs(t, s.Rcpt(strings.Repeat("a", 250)+"@b.test", nil), errBadRecipient)
	require.ErrorIs(t, s.Mail(strings.Repeat("a", 250)+"@b.test", nil), errBadSender)
	require.NoError(t, s.Logout())
	assert.Empty(t, s.key)
}

func TestLoginServer(t *testing.T) {
	t.Parallel()
	var gotUser, gotPass string
	login := &loginServer{authenticate: func(u, p string) error { gotUser, gotPass = u, p; return nil }}
	challenge, done, err := login.Next(nil)
	require.NoError(t, err)
	assert.False(t, done)
	assert.Equal(t, "Username:", string(challenge))
	challenge, done, err = login.Next([]byte("user"))
	require.NoError(t, err)
	assert.False(t, done)
	assert.Equal(t, "Password:", string(challenge))
	_, done, err = login.Next([]byte("pass"))
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, "user", gotUser)
	assert.Equal(t, "pass", gotPass)
	_, _, err = login.Next([]byte("more"))
	require.ErrorIs(t, err, errAuthSyntax)
}

func TestSafeTextAndMultiline(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "ab250x", safeText("a b\r\n250\tx", 10))
	assert.Equal(t, "abc", safeText("abcdef", 3))
	r := multiline(550, smtp.EnhancedCode{5, 1, 1}, []string{"one", "two", "three"})
	assert.Equal(t, "5.1.1 one\n5.1.1 two\nthree", r.Message)
}

func TestBufferPool(t *testing.T) {
	t.Parallel()
	s := &Server{}
	b := s.getBuffer()
	assert.Len(t, b, ChunkSize)
	s.putBuffer(b)
	assert.Len(t, s.getBuffer(), ChunkSize)
}

func testLimits(maxConns, perIP int) trackerLimits {
	return trackerLimits{maxConns: maxConns, maxPerIP: perIP, authDeadline: time.Minute, maxPreAuthCommands: 100}
}

func TestLimitListener(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		maxConns, perIP int
		implicitTLS     bool
		wantReply       string
	}{
		{"global cap", 1, 5, false, replyServerBusy},
		{"per-IP cap", 5, 1, false, replyIPBusy},
		{"implicit TLS closes without a reply", 1, 5, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var lc net.ListenConfig
			inner, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			var open, rejected atomic.Int64
			tracker := newConnTracker(testLimits(tt.maxConns, tt.perIP), func(d int64) { open.Add(d) }, func() { rejected.Add(1) })
			listener := newLimitListener(inner, tracker, tt.implicitTLS)
			t.Cleanup(func() { _ = listener.Close() })

			var dialer net.Dialer
			clientConn, err := dialer.DialContext(t.Context(), "tcp", inner.Addr().String())
			require.NoError(t, err)
			t.Cleanup(func() { _ = clientConn.Close() })
			serverConn, err := listener.Accept()
			require.NoError(t, err)
			assert.Equal(t, int64(1), open.Load())
			assert.NotNil(t, trackedOf(serverConn))
			assert.Nil(t, trackedOf(clientConn), "untracked connections are not tracked")

			// Over the limit: answered and closed, and Accept moves on to
			// the next connection, which fits once s1 is gone.
			c2, err := dialer.DialContext(t.Context(), "tcp", inner.Addr().String())
			require.NoError(t, err)
			t.Cleanup(func() { _ = c2.Close() })
			accepted := make(chan net.Conn, 1)
			go func() {
				c, err := listener.Accept()
				assert.NoError(t, err)
				accepted <- c
			}()
			require.NoError(t, c2.SetReadDeadline(time.Now().Add(waitTimeout)))
			got, err := io.ReadAll(c2)
			require.NoError(t, err)
			assert.Equal(t, tt.wantReply, string(got))
			assert.Equal(t, int64(1), rejected.Load())

			require.NoError(t, serverConn.Close())
			_ = serverConn.Close() // closing twice frees the slot once
			assert.Empty(t, tracker.sem)
			assert.Zero(t, tracker.perIP.len())
			c3, err := dialer.DialContext(t.Context(), "tcp", inner.Addr().String())
			require.NoError(t, err)
			t.Cleanup(func() { _ = c3.Close() })
			s3 := <-accepted
			require.NotNil(t, s3)
			require.NoError(t, s3.Close())
			assert.Zero(t, open.Load())

			// A closed inner listener fails Accept.
			require.NoError(t, listener.Close())
			_, err = listener.Accept()
			require.Error(t, err)
			assert.Empty(t, tracker.sem)
		})
	}
}

func TestHostOf(t *testing.T) {
	t.Parallel()
	assert.Empty(t, hostOf(nil))
	assert.Equal(t, "192.0.2.1", hostOf(&net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 25}))
	assert.Equal(t, "/tmp/sock", hostOf(&net.UnixAddr{Name: "/tmp/sock", Net: "unix"}))
}

func TestTrackedConnDeadlines(t *testing.T) {
	t.Parallel()
	rec := &deadlineRecorder{}
	tracker := newConnTracker(trackerLimits{maxConns: 1, maxPerIP: 1, authDeadline: time.Minute, maxPreAuthCommands: 2}, func(int64) {}, func() {})
	accepted := time.Now().Round(0)
	conn := &trackedConn{Conn: rec, t: tracker, acceptedAt: accepted}
	far := accepted.Add(time.Hour)

	require.NoError(t, conn.SetReadDeadline(far))
	assert.Equal(t, accepted.Add(time.Minute), rec.last, "before AUTH the auth deadline caps reads")
	require.NoError(t, conn.SetReadDeadline(far))
	require.NoError(t, conn.SetReadDeadline(far))
	assert.Equal(t, pastDeadline, rec.last, "the pre-AUTH command budget is spent")

	conn.setAuthenticated(true)
	require.NoError(t, conn.SetReadDeadline(far))
	assert.Equal(t, far, rec.last, "after AUTH the caller's deadline applies")

	until := accepted.Add(10 * time.Minute)
	conn.beginData(until)
	require.NoError(t, conn.SetReadDeadline(far))
	assert.Equal(t, until, rec.last, "DATA never runs past its absolute deadline")
	conn.kick()
	assert.Equal(t, until, rec.last, "a DATA transfer is not kicked")
	tracker.draining.Store(true)
	require.NoError(t, conn.SetReadDeadline(far))
	assert.Equal(t, until, rec.last, "nor expired while draining")
	conn.endData(until)
	require.NoError(t, conn.SetReadDeadline(far))
	assert.Equal(t, pastDeadline, rec.last, "idle connections expire while draining")
}

type deadlineRecorder struct {
	net.Conn
	last time.Time
}

func (d *deadlineRecorder) SetReadDeadline(t time.Time) error {
	d.last = t
	return nil
}

func TestConnCountsAndActivity(t *testing.T) {
	t.Parallel()
	c := newConnCounts(2)
	assert.True(t, c.acquire("a"))
	assert.True(t, c.acquire("a"))
	assert.False(t, c.acquire("a"))
	assert.True(t, c.acquire("b"))
	c.release("a")
	assert.Equal(t, 2, c.len())
	c.release("a")
	c.release("b")
	c.release("missing")
	assert.Zero(t, c.len(), "keys are forgotten at zero")

	a := newActivity()
	require.NoError(t, a.wait(t.Context()))
	a.begin()
	a.begin()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, a.wait(ctx), context.Canceled)
	a.end()
	a.end()
	require.NoError(t, a.wait(t.Context()))

	now := time.Now()
	assert.Equal(t, now, earliest(time.Time{}, now))
	assert.Equal(t, now, earliest(now, time.Time{}))
	assert.Equal(t, now, earliest(now.Add(time.Second), now))
}

func TestListenErrors(t *testing.T) {
	t.Parallel()
	tr := newConnTracker(testLimits(1, 1), func(int64) {}, func() {})
	_, err := tr.listen(t.Context(), "not-an-address", nil, proxySettings{})
	require.Error(t, err)
}

func writeCert(t *testing.T, dir, name string) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: bigOne(), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{name},
	}
	tmpl.Subject.CommonName = name
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	kder, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	certFile, keyFile = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0o600))
	return certFile, keyFile
}

func leafName(t *testing.T, c *tls.Certificate) string {
	t.Helper()
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	require.NoError(t, err)
	return leaf.Subject.CommonName
}

func TestCertReloader(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	certFile, keyFile := writeCert(t, dir, "one.test")
	clk := clock.NewManual(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	reloader, err := NewCertReloader(certFile, keyFile, clk, time.Minute, nil)
	require.NoError(t, err)
	cert, err := reloader.GetCertificate(nil)
	require.NoError(t, err)
	assert.Equal(t, "one.test", leafName(t, cert))

	// Renewed files are picked up after the interval.
	writeCert(t, dir, "two.test")
	future := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(certFile, future, future))
	cert, err = reloader.GetCertificate(nil)
	require.NoError(t, err)
	assert.Equal(t, "one.test", leafName(t, cert), "not before the interval")
	clk.Advance(time.Minute)
	cert, err = reloader.GetCertificate(nil)
	require.NoError(t, err)
	assert.Equal(t, "two.test", leafName(t, cert))

	// A broken renewal keeps the previous certificate.
	require.NoError(t, os.WriteFile(certFile, []byte("not pem"), 0o600))
	clk.Advance(time.Minute)
	cert, err = reloader.GetCertificate(nil)
	require.NoError(t, err)
	assert.Equal(t, "two.test", leafName(t, cert))

	// So does a missing file.
	require.NoError(t, os.Remove(keyFile))
	clk.Advance(time.Minute)
	cert, err = reloader.GetCertificate(nil)
	require.NoError(t, err)
	assert.Equal(t, "two.test", leafName(t, cert))
	require.NoError(t, os.Remove(certFile))
	clk.Advance(time.Minute)
	_, err = reloader.GetCertificate(nil)
	require.NoError(t, err)
}

func TestCertReloaderErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, err := NewCertReloader(filepath.Join(dir, "missing.crt"), filepath.Join(dir, "missing.key"), nil, 0, nil)
	require.Error(t, err)
	certFile, _ := writeCert(t, dir, "x.test")
	_, err = NewCertReloader(certFile, filepath.Join(dir, "missing.key"), nil, 0, nil)
	require.Error(t, err)
	bad := filepath.Join(dir, "bad.key")
	require.NoError(t, os.WriteFile(bad, []byte("junk"), 0o600))
	_, err = NewCertReloader(certFile, bad, nil, 0, nil)
	require.Error(t, err)
}

func TestSelfSignedCertificate(t *testing.T) {
	t.Parallel()
	_, err := SelfSignedCertificate("", time.Now())
	require.Error(t, err)
	c, err := SelfSignedCertificate("smtp.dev", time.Now())
	require.NoError(t, err)
	assert.Equal(t, "smtp.dev", leafName(t, &c))
}

func validConfig() Config {
	return Config{
		Base:    config.Base{Env: config.EnvDev, ServiceName: ServiceName, HTTPAddr: "127.0.0.1:0", AdminAddr: "127.0.0.1:1"},
		CoreURL: "http://core:8080", Hostname: "smtp.test", SubmissionAddr: ":587", SMTPSAddr: ":465",
		TLSReloadInterval: 30 * time.Second, MaxMessageBytes: 26214400, MaxConnections: 1000,
		IdleTimeout: time.Minute, DataTimeout: 5 * time.Minute,
		MaxConnsPerIP: 20, MaxConnsPerKey: 20, AuthDeadline: time.Minute,
		ProxyHeaderTimeout: 5 * time.Second,
	}
}

func TestConfigValidate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"valid", func(*Config) {}, ""},
		{"core url", func(c *Config) { c.CoreURL = "core:8080" }, "CONCORD_CORE_URL"},
		{"hostname", func(c *Config) { c.Hostname = "a b" }, "CONCORD_SMTP_HOSTNAME"},
		{"no listener", func(c *Config) { c.SubmissionAddr, c.SMTPSAddr = "", "" }, "CONCORD_SMTP_SUBMISSION_ADDR"},
		{"bad address", func(c *Config) { c.SMTPSAddr = "465" }, "CONCORD_SMTP_SMTPS_ADDR"},
		{"cert without key", func(c *Config) { c.TLSCertFile = "x.crt" }, "CONCORD_SMTP_TLS_CERT_FILE"},
		{"no cert in prod", func(c *Config) { c.Env = config.EnvProd }, "required outside dev"},
		{"size", func(c *Config) { c.MaxMessageBytes = 10 }, "CONCORD_MAX_MESSAGE_BYTES"},
		{"connections", func(c *Config) { c.MaxConnections = 0 }, "CONCORD_SMTP_MAX_CONNECTIONS"},
		{"timeout", func(c *Config) { c.DataTimeout = 2 * time.Hour }, "CONCORD_SMTP_DATA_TIMEOUT"},
		{"per ip", func(c *Config) { c.MaxConnsPerIP = 0 }, "CONCORD_SMTP_MAX_CONNECTIONS_PER_IP"},
		{"per key", func(c *Config) { c.MaxConnsPerKey = 200_000 }, "CONCORD_SMTP_MAX_CONNECTIONS_PER_KEY"},
		{"auth deadline", func(c *Config) { c.AuthDeadline = 0 }, "CONCORD_SMTP_AUTH_DEADLINE"},
		{"proxy cidrs", func(c *Config) { c.ProxyTrustedCIDRs = []string{"10.0.0.0/16", "2001:db8::1"} }, ""},
		{"proxy trusts all", func(c *Config) { c.ProxyTrustedCIDRs = []string{"0.0.0.0/0"} }, "CONCORD_SMTP_PROXY_TRUSTED_CIDRS"},
		{"proxy not a cidr", func(c *Config) { c.ProxyTrustedCIDRs = []string{"lb"} }, "CONCORD_SMTP_PROXY_TRUSTED_CIDRS"},
		{"proxy timeout", func(c *Config) { c.ProxyHeaderTimeout = 0 }, "CONCORD_SMTP_PROXY_HEADER_TIMEOUT"},
		{"proxy timeout long", func(c *Config) { c.ProxyHeaderTimeout = 2 * time.Minute }, "CONCORD_SMTP_PROXY_HEADER_TIMEOUT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := validConfig()
			tt.mutate(&c)
			err := c.Validate()
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestConfigLoadDefaults(t *testing.T) {
	t.Parallel()
	var cfg Config
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(map[string]string{
		"CONCORD_SERVICE_NAME": ServiceName, "CONCORD_CORE_URL": "http://core:8080",
	})))
	assert.Equal(t, ":587", cfg.SubmissionAddr)
	assert.Equal(t, ":465", cfg.SMTPSAddr)
	assert.Equal(t, int64(26214400), cfg.MaxMessageBytes)
	assert.Equal(t, time.Minute, cfg.IdleTimeout)
	assert.Equal(t, 20, cfg.MaxConnsPerIP)
	assert.Equal(t, 20, cfg.MaxConnsPerKey)
	assert.Equal(t, time.Minute, cfg.AuthDeadline)
	assert.Empty(t, cfg.ProxyTrustedCIDRs, "the PROXY protocol is off by default")
	assert.Equal(t, 5*time.Second, cfg.ProxyHeaderTimeout)

	require.NoError(t, config.Load(&cfg, config.WithEnvironment(map[string]string{
		"CONCORD_SERVICE_NAME": ServiceName, "CONCORD_CORE_URL": "http://core:8080",
		"CONCORD_SMTP_PROXY_TRUSTED_CIDRS": "10.0.0.0/16, 10.1.0.7",
	})))
	assert.Equal(t, []string{"10.0.0.0/16", " 10.1.0.7"}, cfg.ProxyTrustedCIDRs)
	require.NoError(t, config.Load(&cfg, config.WithEnvironment(map[string]string{
		"CONCORD_SERVICE_NAME": ServiceName, "CONCORD_CORE_URL": "http://core:8080",
		"CONCORD_SMTP_PROXY_TRUSTED_CIDRS": "",
	})), "set but empty leaves it off")
	err := config.Load(&cfg, config.WithEnvironment(map[string]string{
		"CONCORD_SERVICE_NAME": ServiceName, "CONCORD_CORE_URL": "http://core:8080",
		"CONCORD_SMTP_PROXY_TRUSTED_CIDRS": "::/0",
	}))
	require.ErrorContains(t, err, "CONCORD_SMTP_PROXY_TRUSTED_CIDRS")
}

func TestConfigTLS(t *testing.T) {
	t.Parallel()
	smtpConfig := validConfig()
	cfg, err := smtpConfig.TLSConfig(nil, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	assert.Equal(t, uint16(tls.VersionTLS12), cfg.MinVersion)
	cert, err := cfg.GetCertificate(nil)
	require.NoError(t, err)
	assert.Equal(t, "smtp.test", leafName(t, cert))

	smtpConfig.Hostname = ""
	_, err = smtpConfig.TLSConfig(nil, nil)
	require.Error(t, err)

	smtpConfig = validConfig()
	smtpConfig.Env = config.EnvProd
	_, err = smtpConfig.TLSConfig(nil, nil)
	require.Error(t, err)

	smtpConfig.TLSCertFile, smtpConfig.TLSKeyFile = writeCert(t, t.TempDir(), "files.test")
	cfg, err = smtpConfig.TLSConfig(clock.Real{}, nil)
	require.NoError(t, err)
	cert, err = cfg.GetCertificate(nil)
	require.NoError(t, err)
	assert.Equal(t, "files.test", leafName(t, cert))

	smtpConfig.TLSKeyFile = smtpConfig.TLSCertFile
	_, err = smtpConfig.TLSConfig(clock.Real{}, nil)
	require.Error(t, err)
}

func TestNewCoreHTTPClient(t *testing.T) {
	t.Parallel()
	h2c, ok := NewCoreHTTPClient("http://core:8080").Transport.(*http.Transport)
	require.True(t, ok)
	assert.True(t, h2c.Protocols.UnencryptedHTTP2())
	assert.False(t, h2c.Protocols.HTTP1())
	tlsTr, ok := NewCoreHTTPClient("https://core:8443").Transport.(*http.Transport)
	require.True(t, ok)
	assert.True(t, tlsTr.Protocols.HTTP1())
	assert.True(t, tlsTr.Protocols.HTTP2())
}

func testDeps(t *testing.T) (service.Deps, *[]server.Hook) {
	t.Helper()
	tel, err := telemetry.Setup(t.Context(), telemetry.Config{ServiceName: ServiceName})
	require.NoError(t, err)
	var hooks []server.Hook
	return service.Deps{
		Logger: slog.New(slog.DiscardHandler), Telemetry: tel, Health: health.New(0),
		OnShutdown: func(h server.Hook) { hooks = append(hooks, h) },
	}, &hooks
}

func TestSetup(t *testing.T) {
	t.Parallel()
	core := newFakeCore()
	c := validConfig()
	c.CoreURL = startCore(t, core)
	c.SubmissionAddr, c.SMTPSAddr = "127.0.0.1:0", "127.0.0.1:0"
	c.ProxyTrustedCIDRs = []string{"10.0.0.0/16"}
	d, hooks := testDeps(t)
	handler, err := Setup(c)(t.Context(), d)
	require.NoError(t, err)
	require.NotNil(t, handler)
	assert.Equal(t, health.StatusOK, d.Health.Ready(t.Context()).Status)
	require.Len(t, *hooks, 1)
	require.NoError(t, (*hooks)[0](t.Context()))
}

func TestSetupErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(*Config, *service.Deps)
	}{
		{"tls", func(c *Config, _ *service.Deps) { c.Env = config.EnvProd }},
		{"options", func(c *Config, _ *service.Deps) {
			c.Hostname = ""
			c.TLSCertFile, c.TLSKeyFile = writeCert(t, t.TempDir(), "x.test")
		}},
		{"listen", func(c *Config, _ *service.Deps) { c.SMTPSAddr = "bad" }},
		{"proxy cidrs", func(c *Config, _ *service.Deps) { c.ProxyTrustedCIDRs = []string{"nope"} }},
		{"readiness", func(_ *Config, d *service.Deps) {
			require.NoError(t, d.Health.Register("smtp", func(context.Context) error { return nil }))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := validConfig()
			c.SubmissionAddr, c.SMTPSAddr = "127.0.0.1:0", "127.0.0.1:0"
			d, _ := testDeps(t)
			tt.mutate(&c, &d)
			_, err := Setup(c)(t.Context(), d)
			require.Error(t, err)
		})
	}
}

func bigOne() *big.Int { return big.NewInt(1) }
