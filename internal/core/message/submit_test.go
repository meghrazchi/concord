package message_test

import (
	"errors"
	"io"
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
	f := newFixture(t)
	res, err := f.svc.SubmitMessage(ctxA(t), envelope(), iotest.OneByteReader(strings.NewReader(raw)))
	require.NoError(t, err)
	require.Len(t, res.Recipients, 2)
	assert.Equal(t, raw, f.blob(t, orgA, res.MessageID), "raw bytes are stored unchanged")

	m, err := f.svc.GetMessage(ctxA(t), string(res.MessageID))
	require.NoError(t, err)
	assert.Equal(t, model.SourceSMTP, m.Source)
	assert.Equal(t, "bounce@acme.com", m.From)
	assert.Equal(t, model.RecipientEnvelope, m.Recipients[0].Type)
	assert.Equal(t, int64(len(raw)), m.SizeBytes)
	assert.Len(t, f.outbox(t), 1)

	again, err := f.svc.SubmitMessage(ctxA(t), envelope(), strings.NewReader(raw))
	require.NoError(t, err)
	assert.Equal(t, res, again)

	_, err = f.svc.SubmitMessage(ctxA(t), envelope(), strings.NewReader(raw+"P.S.\r\n"))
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
