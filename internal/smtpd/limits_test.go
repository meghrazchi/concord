package smtpd

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

// startBDAT authenticates and opens a transaction for one recipient.
func (h *harness) startBDAT(t *testing.T) *rawClient {
	t.Helper()
	user, pass := h.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
	r := h.raw(t)
	r.auth(t, user, pass)
	code, _ := r.cmd(t, "MAIL FROM:<billing@acme.test>")
	require.Equal(t, 250, code)
	code, _ = r.cmd(t, "RCPT TO:<ana@example.org>")
	require.Equal(t, 250, code)
	return r
}

// TestBDATAbortedMidTransfer runs the BDAT paths where go-smtp's Data
// goroutine overlaps RSET, QUIT and a new transaction (run with -race).
func TestBDATAbortedMidTransfer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		chunk string
		abort string
		code  int
	}{
		{"BDAT 0 then RSET", "", "RSET", 250},
		{"BDAT 0 then QUIT", "", "QUIT", 221},
		{"chunk then RSET", "Subject: x\r\n\r\npartial\r\n", "RSET", 250},
		{"chunk then QUIT", "Subject: x\r\n\r\npartial\r\n", "QUIT", 221},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			harness := newHarness(t, nil)
			client := harness.startBDAT(t)
			client.write(t, fmt.Appendf(nil, "BDAT %d\r\n%s", len(tt.chunk), tt.chunk))
			code, _ := client.read(t)
			require.Equal(t, 250, code)
			code, _ = client.cmd(t, tt.abort)
			require.Equal(t, tt.code, code)
			if tt.abort == "RSET" {
				// No new transaction completes on this connection: it is
				// closed. A zero-length chunk is not synchronized with the
				// connection goroutine, so MAIL may still be answered 250
				// before the late transfer marks the connection abandoned;
				// the connection must then end at a following command.
				code, _ = client.cmd(t, "MAIL FROM:<billing@acme.test>")
				require.Contains(t, []int{250, 421}, code)
				for deadline := time.Now().Add(waitTimeout); code == 250 && time.Now().Before(deadline); {
					time.Sleep(time.Millisecond)
					code, _ = client.cmd(t, "NOOP")
				}
				require.Equal(t, 421, code)
			}
			// The connection then ends. After a 421 the server may add its
			// own "421 ... Idle timeout" line: abandoning expires the read
			// deadline, and a command read just before that still gets its
			// 421 reply first. Nothing else may follow.
			for {
				line, err := client.tp.ReadLine()
				if err != nil {
					require.ErrorIs(t, err, io.EOF)
					break
				}
				require.True(t, tt.abort == "RSET" && strings.HasPrefix(line, "421 "), "unexpected line after %s: %q", tt.abort, line)
			}
			// Shutdown waits for every Data goroutine.
			ctx, cancel := context.WithTimeout(t.Context(), waitTimeout)
			defer cancel()
			require.NoError(t, harness.srv.Shutdown(ctx))
			assert.Zero(t, harness.core.cleanSubmissions(), "an aborted transfer never reaches the core")
		})
	}
}

// TestShutdownWaitsForBDAT checks that a BDAT transfer in progress (on its
// own goroutine) is finished before Shutdown returns.
func TestShutdownWaitsForBDAT(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, nil)
	client := harness.startBDAT(t)
	head := "Subject: x\r\n\r\n"
	client.write(t, fmt.Appendf(nil, "BDAT %d\r\n%s", len(head), head))
	code, _ := client.read(t)
	require.Equal(t, 250, code)

	done := make(chan error, 1)
	go func() { done <- harness.srv.Shutdown(context.WithoutCancel(t.Context())) }()
	require.Eventually(t, func() bool { return harness.srv.Ready(t.Context()) != nil }, waitTimeout, time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("Shutdown returned during a transfer: %v", err)
	default:
	}
	tail := "body\r\n"
	client.write(t, fmt.Appendf(nil, "BDAT %d LAST\r\n%s", len(tail), tail))
	code, _ = client.read(t)
	require.Equal(t, 250, code)
	require.NoError(t, <-done)
	assert.Equal(t, head+tail, string(harness.core.wait(t).data))
}

// TestForcedShutdownCancelsBDAT checks that a forced shutdown ends a stuck
// BDAT transfer without submitting it.
func TestForcedShutdownCancelsBDAT(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	r := h.startBDAT(t)
	code, _ := r.cmd(t, "BDAT 0")
	require.Equal(t, 250, code)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, h.srv.Shutdown(ctx), context.Canceled)
	assert.Zero(t, h.core.cleanSubmissions())
}

func TestPerIPConnectionCap(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, func(o *Options) { o.MaxConnsPerIP = 2 })
	harness.raw(t)
	harness.dialStartTLS(t)

	// 587: the third connection is told why before it is closed.
	var d net.Dialer
	c, err := d.DialContext(t.Context(), "tcp", harness.addr(ListenerSubmission))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.SetDeadline(time.Now().Add(waitTimeout)))
	code, msg, err := textproto.NewConn(c).ReadResponse(0)
	require.NoError(t, err)
	assert.Equal(t, 421, code)
	assert.Contains(t, msg, "your address")

	// 465: no plaintext reply is possible, the connection is closed.
	c2, err := smtp.DialTLS(harness.addr(ListenerSMTPS), clientTLS())
	if err == nil {
		t.Cleanup(func() { _ = c2.Close() })
		err = c2.Hello("client.test")
	}
	require.Error(t, err)
}

func TestAuthDeadline(t *testing.T) {
	t.Parallel()
	// The deadline runs from accept. The client sends nothing after the
	// banner, so nothing it does under load (a slow TLS handshake or EHLO
	// under -race -count=10) can race the deadline and see a reset instead
	// of the 421.
	h := newHarness(t, func(o *Options) { o.AuthDeadline = time.Second })
	r := h.dial(t)
	// The idle timeout is long, but AUTH did not happen in time.
	code, msg := r.read(t)
	assert.Equal(t, 421, code, msg)
	_, err := r.tp.ReadLine()
	require.ErrorIs(t, err, io.EOF)
	// TestTrackedConnDeadlines covers lifting the deadline after AUTH.
}

func TestPreAuthCommandBudget(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, func(o *Options) { o.MaxPreAuthCommands = 4 })
	r := harness.raw(t) // TLS handshake read and EHLO: 2 of 4
	code, _ := r.cmd(t, "NOOP")
	require.Equal(t, 250, code)
	code, _ = r.cmd(t, "NOOP")
	require.Equal(t, 250, code)
	code, _ = r.cmd(t, "NOOP")
	assert.Equal(t, 421, code, "the budget is spent")

	// Authentication lifts the budget.
	user, pass := harness.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
	r2 := harness.raw(t)
	r2.auth(t, user, pass)
	for range 10 {
		code, _ = r2.cmd(t, "NOOP")
		require.Equal(t, 250, code)
	}
}

func TestPerKeyConnectionCap(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, func(o *Options) { o.MaxConnsPerKey = 1 })
	user, pass := harness.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
	firstClient := harness.dialTLS(t)
	require.NoError(t, firstClient.Auth(sasl.NewPlainClient("", user, pass)))
	c2 := harness.dialTLS(t)
	serr := smtpErr(t, c2.Auth(sasl.NewPlainClient("", user, pass)))
	assert.Equal(t, 454, serr.Code)
	// Other keys are not affected, and the refusal is not a failed attempt.
	other, otherPass := harness.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
	c3 := harness.dialTLS(t)
	require.NoError(t, c3.Auth(sasl.NewPlainClient("", other, otherPass)))
	assert.False(t, harness.srv.lockout.Locked("127.0.0.1"))

	// The slot is freed when the session ends.
	require.NoError(t, firstClient.Quit())
	require.Eventually(t, func() bool { return harness.srv.keyConns.len() == 1 }, waitTimeout, time.Millisecond)
	c4 := harness.dialTLS(t)
	require.NoError(t, c4.Auth(sasl.NewPlainClient("", user, pass)))
}

func TestDataAbsoluteDeadline(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *Options) { o.SubmitTimeout = 300 * time.Millisecond })
	r := h.startData(t)
	r.write(t, []byte("Subject: slow\r\n"))
	// The client stops sending: the sliding DATA timeout is long, but the
	// transfer as a whole may not exceed the submit timeout.
	code, _ := r.read(t)
	assert.Equal(t, 451, code)
	assert.Zero(t, h.core.cleanSubmissions())
}

// TestDotCRVector documents how ".\r" followed by a byte other than LF is
// read. go-smtp's DATA reader drops the CR before the line scanner sees it,
// so the sequence does not end DATA here and arrives at the core as a line
// holding a single dot, with the bytes that follow it still in the message:
// nothing after it is run as a command. The outbound relay dot-stuffs every
// line it sends (a contract of the core's send path), so the dot line can
// never end DATA downstream.
func TestDotCRVector(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	r := h.startData(t)
	const smuggled = "MAIL FROM:<evil@attacker.test>\r\n"
	r.write(t, []byte("Subject: x\r\n\r\nhello\r\n.\r\r\n.\r\n"+smuggled+".\r\n"))
	code, _ := r.read(t)
	require.Equal(t, 250, code)
	code, _ = r.cmd(t, "HELP")
	assert.Equal(t, 502, code, "the smuggled MAIL was not run")
	sub := h.core.wait(t)
	assert.Equal(t, "Subject: x\r\n\r\nhello\r\n\r\n.\r\n"+smuggled, string(sub.data))
}
