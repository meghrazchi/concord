package smtpd

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const simpleMessage = "From: billing@acme.test\r\nTo: ana@example.org\r\nSubject: Receipt 1042\r\n\r\nThanks.\r\n"

func TestAuthRefusedBeforeTLS(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, nil)
	client, err := smtp.Dial(harness.addr(ListenerSubmission))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Hello("client.test"))

	ok, _ := client.Extension("STARTTLS")
	assert.True(t, ok, "STARTTLS must be offered on 587")
	ok, _ = client.Extension("AUTH")
	assert.False(t, ok, "AUTH must not be offered before TLS")

	user, pass := harness.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
	serr := smtpErr(t, client.Auth(sasl.NewPlainClient("", user, pass)))
	assert.Equal(t, 530, serr.Code)
	assert.Equal(t, smtp.EnhancedCode{5, 7, 0}, serr.EnhancedCode)

	// No relaying without AUTH (open relay check).
	serr = smtpErr(t, client.Mail("billing@acme.test", nil))
	assert.Equal(t, 530, serr.Code)
	assert.Zero(t, harness.core.authCalls)
}

func TestHappyPaths(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		dial func(h *harness, t *testing.T) *smtp.Client
		mech func(user, pass string) sasl.Client
	}{
		{"587 STARTTLS PLAIN", (*harness).dialStartTLS, func(u, p string) sasl.Client { return sasl.NewPlainClient("", u, p) }},
		{"465 implicit TLS LOGIN", (*harness).dialTLS, sasl.NewLoginClient},
		{"465 PLAIN with matching identity", (*harness).dialTLS, func(u, p string) sasl.Client { return sasl.NewPlainClient(u, u, p) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			harness := newHarness(t, nil)
			user, pass := harness.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
			client := tt.dial(harness, t)
			_, isTLS := client.TLSConnectionState()
			require.True(t, isTLS)
			ok, mechs := client.Extension("AUTH")
			require.True(t, ok)
			assert.Equal(t, "PLAIN LOGIN", mechs)
			size, ok := client.MaxMessageSize()
			require.True(t, ok)
			assert.Equal(t, DefaultMaxMessageBytes, size)
			require.NoError(t, client.Auth(tt.mech(user, pass)))

			resp, err := send(t, client, []string{"ana@example.org", "bo@example.org"}, simpleMessage)
			require.NoError(t, err)
			assert.Equal(t, "2.0.0 Queued as msg_test1", resp.StatusText)

			sub := harness.core.wait(t)
			assert.True(t, sub.clean)
			assert.Equal(t, user+"_"+pass, sub.key, "the rebuilt key is forwarded as bearer")
			assert.Equal(t, "billing@acme.test", sub.env.GetMailFrom())
			assert.Equal(t, []string{"ana@example.org", "bo@example.org"}, sub.env.GetRcptTo())
			assert.Equal(t, corev1.Stream_STREAM_UNSPECIFIED, sub.env.GetStream())
			assert.Equal(t, simpleMessage, string(sub.data))
			require.NoError(t, client.Quit())
			assert.NotContains(t, harness.logs.String(), pass, "the secret must never be logged")
			assert.NotContains(t, harness.logs.String(), "ana@example.org", "addresses must never be logged")
		})
	}
}

func TestAuthRefusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		creds     func(t *testing.T, h *harness) (user, pass string)
		authErr   error
		wantCode  int
		coreCalls int
	}{
		{
			"live key refused locally", func(t *testing.T, h *harness) (string, string) {
				t.Helper()
				return h.core.addKey(t, authn.KindLive, corev1.CredentialKind_CREDENTIAL_KIND_LIVE)
			}, nil, 535, 0,
		},
		{
			"smtp prefix but core principal of another kind", func(t *testing.T, h *harness) (string, string) {
				t.Helper()
				return h.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_LIVE)
			}, nil, 535, 1,
		},
		{
			"malformed password", func(t *testing.T, h *harness) (string, string) {
				t.Helper()
				u, _ := h.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
				return u, "short"
			}, nil, 535, 0,
		},
		{
			"unknown key", func(t *testing.T, _ *harness) (string, string) {
				t.Helper()
				k, err := authn.Generate(authn.KindSMTP)
				require.NoError(t, err)
				return k.Prefix(), k.Reveal()[len(k.Prefix())+1:]
			}, nil, 535, 1,
		},
		{
			"core unavailable", func(t *testing.T, h *harness) (string, string) {
				t.Helper()
				return h.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
			}, reason.Errorf(reason.Unavailable, "down"), 454, 1,
		},
		{
			"address outside the organization's allowlist", func(t *testing.T, h *harness) (string, string) {
				t.Helper()
				return h.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
			}, reason.Errorf(reason.IPNotAllowed, ""), 535, 1,
		},
		{
			"identity differs from username", func(t *testing.T, h *harness) (string, string) {
				t.Helper()
				u, p := h.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
				return "other\x00" + u, p
			}, nil, 535, 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			harness := newHarness(t, nil)
			harness.core.setAuthErr(tt.authErr)
			user, pass := tt.creds(t, harness)
			c := harness.dialTLS(t)
			var client sasl.Client
			if identity, u, ok := strings.Cut(user, "\x00"); ok {
				client = sasl.NewPlainClient(identity, u, pass)
			} else {
				client = sasl.NewPlainClient("", user, pass)
			}
			serr := smtpErr(t, c.Auth(client))
			assert.Equal(t, tt.wantCode, serr.Code)
			assert.Equal(t, tt.coreCalls, harness.core.authCalls)
			serr = smtpErr(t, c.Mail("billing@acme.test", nil))
			assert.Equal(t, 530, serr.Code, "a refused AUTH leaves the session unauthenticated")
		})
	}
}

func TestAuthMechanismAndExchangeErrors(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	r := h.raw(t)
	code, _ := r.cmd(t, "AUTH CRAM-MD5")
	assert.Equal(t, 504, code)
	// LOGIN with the username as initial response.
	user, pass := h.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
	code, challenge := r.cmd(t, "AUTH LOGIN "+base64.StdEncoding.EncodeToString([]byte(user)))
	require.Equal(t, 334, code)
	decoded, err := base64.StdEncoding.DecodeString(challenge)
	require.NoError(t, err)
	assert.Equal(t, "Password:", string(decoded))
	code, _ = r.cmd(t, base64.StdEncoding.EncodeToString([]byte(pass)))
	assert.Equal(t, 235, code)
}

// The core checks an organization's IP allowlist against the address of
// the submitting client, not of this server.
func TestAuthenticateForwardsTheClientAddress(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, nil)
	user, pass := harness.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
	require.NoError(t, harness.dialTLS(t).Auth(sasl.NewPlainClient("", user, pass)))
	harness.core.mu.Lock()
	defer harness.core.mu.Unlock()
	assert.Equal(t, "127.0.0.1", harness.core.clientAddress)
}

func TestLockout(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, nil)
	user, pass := harness.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
	bad := strings.Repeat("a", authn.SecretLen)
	for range 5 {
		c := harness.dialTLS(t)
		assert.Equal(t, 535, smtpErr(t, c.Auth(sasl.NewPlainClient("", user, bad))).Code)
	}
	// Locked: even the right password is refused with a temporary reply on a
	// new connection from the same address.
	c2 := harness.dialTLS(t)
	serr := smtpErr(t, c2.Auth(sasl.NewPlainClient("", user, pass)))
	assert.Equal(t, 454, serr.Code)
	assert.Equal(t, smtp.EnhancedCode{4, 7, 0}, serr.EnhancedCode)

	harness.clock.Advance(15*60e9 + 1)
	c3 := harness.dialTLS(t)
	require.NoError(t, c3.Auth(sasl.NewPlainClient("", user, pass)))
}

func TestEnvelopeChecks(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, func(o *Options) { o.MaxMessagesPerConn = 1 })
	client := harness.authedClient(t)

	assert.Equal(t, 550, smtpErr(t, client.Mail("", nil)).Code, "null sender")
	assert.Equal(t, 501, smtpErr(t, client.Mail("no-at-sign", nil)).Code)
	require.NoError(t, client.Mail("billing@acme.test", nil))
	assert.Equal(t, 501, smtpErr(t, client.Rcpt("no-at-sign", nil)).Code)
	for i := range DefaultMaxRecipients {
		require.NoError(t, client.Rcpt(fmt.Sprintf("r%d@example.org", i), nil))
	}
	serr := smtpErr(t, client.Rcpt("one-too-many@example.org", nil))
	assert.Equal(t, 452, serr.Code)
	w, err := client.Data()
	require.NoError(t, err)
	_, err = w.Write([]byte(simpleMessage))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	assert.Len(t, harness.core.wait(t).env.GetRcptTo(), DefaultMaxRecipients)

	serr = smtpErr(t, client.Mail("billing@acme.test", nil))
	assert.Equal(t, 421, serr.Code, "messages per connection are capped")
}

func TestSmugglingVectors(t *testing.T) {
	t.Parallel()
	const smuggled = "MAIL FROM:<evil@attacker.test>\r\nRCPT TO:<victim@example.org>\r\nDATA\r\nSmuggled\r\n"
	tests := []struct {
		name string
		data string
	}{
		{"bare LF line ending", "Subject: x\r\n\r\nhello\nworld\r\n.\r\n"},
		{"bare CR line ending", "Subject: x\r\n\r\nhello\rworld\r\n.\r\n"},
		{"LF dot CRLF", "Subject: x\r\n\r\nhello\n.\r\n" + smuggled + ".\r\n"},
		{"CRLF dot LF", "Subject: x\r\n\r\nhello\r\n.\n" + smuggled + ".\r\n"},
		{"LF dot LF", "Subject: x\r\n\r\nhello\n.\n" + smuggled + ".\r\n"},
		{"CR dot CR", "Subject: x\r\n\r\nhello\r.\r" + smuggled + ".\r\n"},
		{"CR dot CRLF", "Subject: x\r\n\r\nhello\r.\r\n" + smuggled + ".\r\n"},
		{"bare LF in headers", "Subject: x\nX-Other: y\r\n\r\nbody\r\n.\r\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			harness := newHarness(t, nil)
			client := harness.startData(t)
			payload := tt.data
			if !strings.HasSuffix(payload, "\r\n.\r\n") {
				payload += "\r\n.\r\n"
			}
			client.write(t, []byte(payload))
			code, msg := client.read(t)
			assert.Equal(t, 550, code)
			assert.True(t, strings.HasPrefix(msg, "5.6.0"), msg)
			// Exactly one reply: the smuggled commands were consumed as data,
			// so the next reply is HELP's own (no 250 of a smuggled MAIL).
			code, _ = client.cmd(t, "HELP")
			assert.Equal(t, 502, code)
			code, _ = client.cmd(t, "QUIT")
			assert.Equal(t, 221, code)
			_, err := client.tp.ReadLine()
			require.ErrorIs(t, err, io.EOF)
			assert.Zero(t, harness.core.cleanSubmissions(), "nothing may reach the core")
		})
	}
}

func TestBareLineEndingAbortsOpenStream(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	r := h.startData(t)
	clean := bytes.Repeat([]byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcde\r\n"), (ChunkSize/64)+10)
	r.write(t, []byte("Subject: big\r\n\r\n"))
	r.write(t, clean)
	r.write(t, []byte("bad\nline\r\n.\r\n"))
	code, _ := r.read(t)
	assert.Equal(t, 550, code)
	sub := h.core.wait(t)
	assert.False(t, sub.clean, "the core stream must be aborted, not closed")
	assert.Zero(t, h.core.cleanSubmissions())
}

func TestStreamingInChunks(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, nil)
	c := harness.authedClient(t)
	line := strings.Repeat("x", 998) + "\r\n"
	var b strings.Builder
	b.WriteString("Subject: large\r\nX-Concord-Stream: Marketing\r\nX-Concord-Idempotency-Key: order-1042\r\n\r\n")
	for b.Len() < 2*ChunkSize+ChunkSize/2 {
		b.WriteString(line)
	}
	b.WriteString(".leading dot survives unstuffing\r\n")
	body := b.String()
	_, err := send(t, c, []string{"ana@example.org"}, body)
	require.NoError(t, err)
	sub := harness.core.wait(t)
	require.True(t, sub.clean)
	assert.Equal(t, body, string(sub.data))
	require.Len(t, sub.chunks, 3)
	for i, n := range sub.chunks {
		if i < len(sub.chunks)-1 {
			assert.Equal(t, ChunkSize, n, "chunk %d", i)
		} else {
			assert.LessOrEqual(t, n, ChunkSize)
		}
	}
	assert.Equal(t, corev1.Stream_STREAM_MARKETING, sub.env.GetStream())
	assert.Equal(t, "order-1042", sub.env.GetIdempotencyKey())
}

func TestExactChunkMultiple(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, nil)
	c := harness.authedClient(t)
	head := "Subject: exact\r\n\r\n"
	line := strings.Repeat("y", 62) + "\r\n"
	var b strings.Builder
	b.WriteString(head)
	for b.Len()+len(line) <= ChunkSize {
		b.WriteString(line)
	}
	b.WriteString(strings.Repeat("z", ChunkSize-b.Len()-2) + "\r\n")
	require.Equal(t, ChunkSize, b.Len())
	_, err := send(t, c, []string{"ana@example.org"}, b.String())
	require.NoError(t, err)
	sub := harness.core.wait(t)
	assert.Equal(t, []int{ChunkSize}, sub.chunks)
}

func TestSizeLimit(t *testing.T) {
	t.Parallel()
	const limit = 64 << 10
	harness := newHarness(t, func(o *Options) { o.MaxMessageBytes = limit })
	c := harness.authedClient(t)
	size, ok := c.MaxMessageSize()
	require.True(t, ok)
	assert.Equal(t, limit, size)

	serr := smtpErr(t, c.Mail("billing@acme.test", &smtp.MailOptions{Size: limit + 1}))
	assert.Equal(t, 552, serr.Code)

	body := "Subject: too big\r\n\r\n" + strings.Repeat(strings.Repeat("q", 98)+"\r\n", limit/100+10)
	_, err := send(t, c, []string{"ana@example.org"}, body)
	serr = smtpErr(t, err)
	assert.Equal(t, 552, serr.Code)
	assert.Equal(t, smtp.EnhancedCode{5, 3, 4}, serr.EnhancedCode)
	assert.Zero(t, harness.core.cleanSubmissions())
}

func TestHeaderSectionTooLarge(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	c := h.authedClient(t)
	var b strings.Builder
	for b.Len() <= ChunkSize+1000 {
		b.WriteString("X-Filler: " + strings.Repeat("h", 80) + "\r\n")
	}
	b.WriteString("\r\nbody\r\n")
	_, err := send(t, c, []string{"ana@example.org"}, b.String())
	assert.Equal(t, 552, smtpErr(t, err).Code)
	assert.Empty(t, h.core.submissions())
}

func TestControlHeaders(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		headers   string
		wantCode  int
		wantKey   string
		wantStrm  corev1.Stream
		noMessage bool
	}{
		{"defaults", "Subject: x\n", 250, "", corev1.Stream_STREAM_UNSPECIFIED, false},
		{"message-id fallback", "Message-ID: <abc@acme.test>\nSubject: x\n", 250, "<abc@acme.test>", corev1.Stream_STREAM_UNSPECIFIED, false},
		{"explicit key wins", "Message-ID: <abc@acme.test>\nX-Concord-Idempotency-Key: k-1\n", 250, "k-1", corev1.Stream_STREAM_UNSPECIFIED, false},
		{"folded stream header", "X-Concord-Stream:\n transactional\n", 250, "", corev1.Stream_STREAM_TRANSACTIONAL, false},
		{"unknown stream", "X-Concord-Stream: bulk\n", 550, "", 0, true},
		{"key with spaces", "X-Concord-Idempotency-Key: a b\n", 550, "", 0, true},
		{"headers only", "Subject: x\n", 250, "", corev1.Stream_STREAM_UNSPECIFIED, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			harness := newHarness(t, nil)
			c := harness.authedClient(t)
			msg := message(tt.headers, "body\r\n")
			if tt.noMessage && tt.wantCode == 250 {
				msg = strings.ReplaceAll(tt.headers, "\n", "\r\n")
			}
			_, err := send(t, c, []string{"ana@example.org"}, msg)
			if tt.wantCode != 250 {
				assert.Equal(t, tt.wantCode, smtpErr(t, err).Code)
				assert.Empty(t, harness.core.submissions())
				return
			}
			require.NoError(t, err)
			sub := harness.core.wait(t)
			assert.Equal(t, tt.wantKey, sub.env.GetIdempotencyKey())
			assert.Equal(t, tt.wantStrm, sub.env.GetStream())
			assert.Equal(t, msg, string(sub.data))
		})
	}
}

func TestCoreReplies(t *testing.T) {
	t.Parallel()
	recipients := func(results ...*corev1.RecipientResult) func(*submission) (*corev1.SubmitMessageResponse, error) {
		return func(*submission) (*corev1.SubmitMessageResponse, error) {
			return &corev1.SubmitMessageResponse{MessageId: "msg_x", Recipients: results}, nil
		}
	}
	suppressed := &corev1.RecipientResult{Email: "ana@example.org", Status: corev1.RecipientStatus_RECIPIENT_STATUS_SUPPRESSED, Reason: "SUPPRESSED"}
	tests := []struct {
		name     string
		fn       func(*submission) (*corev1.SubmitMessageResponse, error)
		wantCode int
		wantEnh  smtp.EnhancedCode
		wantText string
	}{
		{"domain not verified", errFn(reason.DomainNotVerified, nil), 550, smtp.EnhancedCode{5, 7, 1}, "Sender domain is not verified"},
		{"rate limited with retry", errFn(reason.RateLimited, map[string]string{"retry_after": "30"}), 452, smtp.EnhancedCode{4, 7, 1}, "retry after 30 seconds"},
		{"too large", errFn(reason.MessageTooLarge, nil), 552, smtp.EnhancedCode{5, 3, 4}, "Message too large"},
		{"malware", errFn(reason.MalwareDetected, nil), 554, smtp.EnhancedCode{5, 7, 1}, "malware"},
		{"revoked mid-session", errFn(reason.Unauthenticated, nil), 535, smtp.EnhancedCode{5, 7, 8}, "credentials"},
		{"all suppressed", recipients(suppressed), 550, smtp.EnhancedCode{5, 1, 1}, "<ana@example.org> not accepted"},
		{
			"suppressed without reason code",
			recipients(&corev1.RecipientResult{Email: "ana@example.org", Status: corev1.RecipientStatus_RECIPIENT_STATUS_SUPPRESSED}),
			550,
			smtp.EnhancedCode{5, 1, 1},
			"suppressed",
		},
		{
			"rejected without reason code",
			recipients(&corev1.RecipientResult{Email: "ana@example.org\r\n250 injected", Status: corev1.RecipientStatus_RECIPIENT_STATUS_REJECTED}),
			550,
			smtp.EnhancedCode{5, 1, 3},
			"<ana@example.org250injected>",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, nil)
			h.core.setSubmit(tt.fn)
			c := h.authedClient(t)
			_, err := send(t, c, []string{"ana@example.org"}, simpleMessage)
			serr := smtpErr(t, err)
			assert.Equal(t, tt.wantCode, serr.Code)
			assert.Equal(t, tt.wantEnh, serr.EnhancedCode)
			assert.Contains(t, serr.Message, tt.wantText)
			assert.NotContains(t, serr.Message, "core detail")
		})
	}
}

func errFn(r reason.Reason, md map[string]string) func(*submission) (*corev1.SubmitMessageResponse, error) {
	return func(*submission) (*corev1.SubmitMessageResponse, error) {
		return nil, reason.NewError(r, "core detail", md)
	}
}

func TestPartialRecipients(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.core.setSubmit(func(*submission) (*corev1.SubmitMessageResponse, error) {
		return &corev1.SubmitMessageResponse{MessageId: "msg_p", Recipients: []*corev1.RecipientResult{
			{Email: "ana@example.org", Status: corev1.RecipientStatus_RECIPIENT_STATUS_QUEUED},
			{Email: "bo@example.org", Status: corev1.RecipientStatus_RECIPIENT_STATUS_SUPPRESSED, Reason: "SUPPRESSED"},
		}}, nil
	})
	c := h.authedClient(t)
	resp, err := send(t, c, []string{"ana@example.org", "bo@example.org"}, simpleMessage)
	require.NoError(t, err)
	assert.Contains(t, resp.StatusText, "Queued as msg_p")
	assert.Contains(t, resp.StatusText, "<bo@example.org> not accepted: Recipient is suppressed")
}

func TestQueuedWithoutMessageID(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.core.setSubmit(func(*submission) (*corev1.SubmitMessageResponse, error) {
		return &corev1.SubmitMessageResponse{}, nil
	})
	c := h.authedClient(t)
	resp, err := send(t, c, []string{"ana@example.org"}, simpleMessage)
	require.NoError(t, err)
	assert.Equal(t, "2.0.0 Queued", resp.StatusText)
}

func TestBDATIsScanned(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, nil)
	user, pass := harness.core.addKey(t, authn.KindSMTP, corev1.CredentialKind_CREDENTIAL_KIND_SMTP)
	r := harness.raw(t)
	r.auth(t, user, pass)
	code, _ := r.cmd(t, "MAIL FROM:<billing@acme.test>")
	require.Equal(t, 250, code)
	code, _ = r.cmd(t, "RCPT TO:<ana@example.org>")
	require.Equal(t, 250, code)
	chunk := "Subject: x\r\n\r\nbare\nlf\r\n"
	r.write(t, []byte(fmt.Sprintf("BDAT %d LAST\r\n%s", len(chunk), chunk)))
	code, _ = r.read(t)
	assert.Equal(t, 550, code)
	assert.Zero(t, harness.core.cleanSubmissions())
}

func TestShutdownDrainsSessions(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, nil)
	idle := harness.raw(t)
	busy := harness.startData(t)
	head := []byte("Subject: drain\r\n\r\n")
	busy.write(t, head)
	filler := bytes.Repeat([]byte(strings.Repeat("d", 62)+"\r\n"), ChunkSize/64+1)
	busy.write(t, filler)
	<-harness.core.firstChunk // the DATA transfer is in progress at the core

	done := make(chan error, 1)
	go func() { done <- harness.srv.Shutdown(context.WithoutCancel(t.Context())) }()

	code, msg := idle.read(t)
	assert.Equal(t, 421, code, "idle sessions are told to go away: %s", msg)

	busy.write(t, []byte("tail\r\n.\r\n"))
	code, _ = busy.read(t)
	assert.Equal(t, 250, code, "the DATA transfer in progress completes")
	sub := harness.core.wait(t)
	assert.True(t, sub.clean)
	assert.Equal(t, string(head)+string(filler)+"tail\r\n", string(sub.data))
	code, _ = busy.read(t)
	assert.Equal(t, 421, code, "after DATA the session is closed")
	require.NoError(t, <-done)
	require.Error(t, harness.srv.Ready(t.Context()))
}

func TestShutdownForcedWhenBudgetEnds(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	busy := h.startData(t)
	busy.write(t, []byte("Subject: stuck\r\n\r\n"))
	busy.write(t, bytes.Repeat([]byte(strings.Repeat("s", 62)+"\r\n"), ChunkSize/64+1))
	<-h.core.firstChunk

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := h.srv.Shutdown(ctx)
	require.ErrorIs(t, err, context.Canceled)
	sub := h.core.wait(t)
	assert.False(t, sub.clean, "a cut-off transfer is never submitted")
	_, rerr := busy.tp.ReadLine()
	require.Error(t, rerr, "the connection was closed")
}
