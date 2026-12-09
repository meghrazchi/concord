package message_test

import (
	"errors"
	"io"
	"net/mail"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const raw = "From: Billing <billing@acme.com>\r\n" +
	"To: ana@example.org\r\n" +
	"Subject: Receipt\r\n" +
	"Message-ID: <abc@acme.com>\r\n" +
	"Date: Sat, 05 Dec 2026 09:59:00 +0000\r\n" +
	"\r\n" +
	"Thanks.\r\n"

func envelope() message.Envelope {
	return message.Envelope{
		MailFrom: "bounce@acme.com", RcptTo: []string{"ana@example.org", "bob@example.org"},
		IdempotencyKey: "<abc@acme.com>",
	}
}

func TestSubmitAccepted(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	res, err := fixture.svc.SubmitMessage(ctxA(t), envelope(), iotest.OneByteReader(strings.NewReader(raw)))
	require.NoError(t, err)
	require.Len(t, res.Recipients, 2)
	assert.Equal(t, raw, fixture.blob(t, res.MessageID), "raw bytes are stored unchanged")

	m, err := fixture.svc.GetMessage(ctxA(t), string(res.MessageID))
	require.NoError(t, err)
	assert.Equal(t, model.SourceSMTP, m.Source)
	assert.Equal(t, "bounce@acme.com", m.From)
	assert.Equal(t, model.RecipientEnvelope, m.Recipients[0].Type)
	assert.Equal(t, int64(len(raw)), m.SizeBytes)
	assert.Len(t, fixture.outbox(t), 1)

	again, err := fixture.svc.SubmitMessage(ctxA(t), envelope(), strings.NewReader(raw))
	require.NoError(t, err)
	assert.Equal(t, res, again)

	_, err = fixture.svc.SubmitMessage(ctxA(t), envelope(), strings.NewReader(raw+"P.S.\r\n"))
	requireReason(t, err, reason.IdempotencyConflict)
}

func TestSubmitRejections(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		env    func(*message.Envelope)
		body   string
		reason reason.Reason
	}{
		{"bare lf", nil, "From: billing@acme.com\r\n\r\nsmuggled\n.\r\n", reason.ContentRejected},
		{"bare lf in header", nil, "From: billing@acme.com\nTo: x@y.org\r\n\r\nx\r\n", reason.ContentRejected},
		{"bare cr", nil, "From: billing@acme.com\r\n\r\nsmuggled\r.\r\n", reason.ContentRejected},
		{"trailing cr", nil, "From: billing@acme.com\r\n\r\nx\r", reason.ContentRejected},
		{"too large", nil, "From: billing@acme.com\r\n\r\n" + strings.Repeat("x", maxMsg), reason.MessageTooLarge},
		{"empty", nil, "", reason.InvalidArgument},
		{"malformed header", nil, "no header block at all\r\n", reason.InvalidArgument},
		{"no from", nil, "To: a@b.org\r\n\r\nx\r\n", reason.DomainNotAligned},
		{"two from headers", nil, "From: billing@acme.com\r\nFrom: ceo@globex.com\r\n\r\nx\r\n", reason.DomainNotAligned},
		{"two from addresses", nil, "From: billing@acme.com, ceo@globex.com\r\n\r\nx\r\n", reason.DomainNotAligned},
		{"from literal", nil, "From: a@[127.0.0.1]\r\n\r\nx\r\n", reason.DomainNotAligned},
		{"from other tenant", nil, "From: ceo@globex.com\r\n\r\nx\r\n", reason.DomainNotAligned},
		{"envelope not aligned", func(e *message.Envelope) { e.MailFrom = "bounce@globex.com" }, raw, reason.DomainNotAligned},
		{"bad mail from", func(e *message.Envelope) { e.MailFrom = "nope" }, raw, reason.InvalidArgument},
		{"bad rcpt", func(e *message.Envelope) { e.RcptTo = []string{"nope"} }, raw, reason.InvalidRecipient},
		{"no rcpt", func(e *message.Envelope) { e.RcptTo = nil }, raw, reason.InvalidArgument},
		{"no key", func(e *message.Envelope) { e.IdempotencyKey = "" }, raw, reason.InvalidArgument},
		{"bad stream", func(e *message.Envelope) { e.Stream = "bulk" }, raw, reason.InvalidArgument},
		{"marketing without unsubscribe", func(e *message.Envelope) { e.Stream = model.StreamMarketing }, raw, reason.ComplianceMissing},
		{"two subjects", nil, "From: billing@acme.com\r\nSubject: a\r\nSubject: b\r\n\r\nx\r\n", reason.InvalidArgument},
		{"two to headers", nil, "From: billing@acme.com\r\nTo: a@x.org\r\nto: b@x.org\r\n\r\nx\r\n", reason.InvalidArgument},
		{"two reply-to headers", nil, "From: billing@acme.com\r\nReply-To: a@x.org\r\nReply-To: b@x.org\r\n\r\nx\r\n", reason.InvalidArgument},
		{"two message ids", nil, "From: billing@acme.com\r\nMessage-ID: <a@acme.com>\r\nMessage-Id: <b@acme.com>\r\n\r\nx\r\n", reason.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			env := envelope()
			if tc.env != nil {
				tc.env(&env)
			}
			_, err := f.svc.SubmitMessage(ctxA(t), env, strings.NewReader(tc.body))
			requireReason(t, err, tc.reason)
			assert.Empty(t, f.outbox(t))
		})
	}
}

func TestSubmitRewritesHeaders(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, body string
		wantBody   string
	}{
		{
			"bcc removed, folded too", "From: billing@acme.com\r\nBcc: secret@x.org,\r\n\tother@x.org\r\nTo: ana@example.org\r\n" +
				"BCC: third@x.org\r\nMessage-ID: <m@acme.com>\r\nDate: Sat, 05 Dec 2026 09:59:00 +0000\r\n\r\nBcc: kept in the body\r\n",
			"Bcc: kept in the body\r\n",
		},
		{"missing message-id and date added", "From: billing@acme.com\r\nTo: ana@example.org\r\n\r\nHi\r\n", "Hi\r\n"},
		{"header only", "From: billing@acme.com\r\nBcc: secret@x.org\r\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			res, err := f.svc.SubmitMessage(ctxA(t), envelope(), strings.NewReader(tc.body))
			require.NoError(t, err)
			stored := f.blob(t, res.MessageID)
			assert.NotContains(t, stored, "secret@x.org")
			assert.NotContains(t, stored, "other@x.org")
			assert.NotContains(t, stored, "third@x.org")
			msg, err := mail.ReadMessage(strings.NewReader(stored))
			require.NoError(t, err)
			assert.Len(t, msg.Header["Message-Id"], 1)
			assert.Len(t, msg.Header["Date"], 1)
			_, err = msg.Header.Date()
			require.NoError(t, err)
			assert.Equal(t, "billing@acme.com", msg.Header.Get("From"))
			body, err := io.ReadAll(msg.Body)
			require.NoError(t, err)
			assert.Equal(t, tc.wantBody, string(body))
		})
	}

	f := newFixture(t)
	res, err := f.svc.SubmitMessage(ctxA(t), envelope(), strings.NewReader("From: billing@acme.com\r\n\r\nHi\r\n"))
	require.NoError(t, err)
	assert.Contains(t, f.blob(t, res.MessageID), "Message-ID: <"+string(res.MessageID)+"@acme.com>\r\n")
}

func TestSubmitMarketingCompliant(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	env := envelope()
	env.Stream = model.StreamMarketing
	body := "From: news@acme.com\r\nList-Unsubscribe: <https://u.acme.com/x>\r\n" +
		"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n\r\nNews\r\n"
	_, err := f.svc.SubmitMessage(ctxA(t), env, strings.NewReader(body))
	require.NoError(t, err)
}

func TestSubmitAuthorization(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, err := f.svc.SubmitMessage(t.Context(), envelope(), strings.NewReader(raw))
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	readOnly := rpc.WithPrincipal(t.Context(), principal(orgA, credA, model.CredentialSMTP, model.ScopeSendRead))
	_, err = f.svc.SubmitMessage(readOnly, envelope(), strings.NewReader(raw))
	require.ErrorIs(t, err, model.ErrPermissionDenied)
}

func TestSubmitReadError(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	boom := errors.New("stream broke")
	_, err := f.svc.SubmitMessage(ctxA(t), envelope(), io.MultiReader(strings.NewReader("From: a"), iotest.ErrReader(boom)))
	require.ErrorIs(t, err, boom)
}

func TestSubmitAllowedFrom(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := principal(orgA, credA, model.CredentialSMTP)
	p.AllowedFrom = "billing@acme.com"
	ctx := rpc.WithPrincipal(t.Context(), p)
	_, err := f.svc.SubmitMessage(ctx, envelope(), strings.NewReader(raw))
	requireReason(t, err, reason.UnauthorizedScope) // the envelope sender differs

	env := envelope()
	env.MailFrom = "billing@acme.com"
	_, err = f.svc.SubmitMessage(ctx, env, strings.NewReader(raw))
	require.NoError(t, err)
}
