package message

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Envelope is the SMTP envelope of a raw submission.
type Envelope struct {
	// MailFrom is the envelope sender.
	MailFrom string
	// RcptTo are the envelope recipients (1-50).
	RcptTo []string
	// Stream is the stream; StreamAll means transactional.
	Stream model.Stream
	// IdempotencyKey is required (X-Concord-Idempotency-Key or Message-ID).
	IdempotencyKey string
}

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

func notAligned(msg string) error {
	return &model.RejectionError{Reason: reason.DomainNotAligned, Message: msg}
}

// errBareLineEnding is returned for a CR or LF that is not part of a CRLF
// pair: such messages enable SMTP smuggling and are refused.
var errBareLineEnding = errors.New("bare CR or LF")

// crlfWriter accepts only CRLF line endings, across write boundaries.
type crlfWriter struct {
	pendingCR bool
}

func (w *crlfWriter) Write(p []byte) (int, error) {
	for i, c := range p {
		switch {
		case w.pendingCR && c != '\n':
			return i, errBareLineEnding
		case c == '\n' && !w.pendingCR:
			return i, errBareLineEnding
		}
		w.pendingCR = c == '\r'
	}
	return len(p), nil
}

// readRaw reads body up to limit bytes, enforcing CRLF line endings.
func readRaw(body io.Reader, limit int64) ([]byte, error) {
	var buf bytes.Buffer
	check := &crlfWriter{}
	_, err := io.Copy(io.MultiWriter(check, &buf), io.LimitReader(body, limit+1))
	switch {
	case errors.Is(err, errBareLineEnding):
		return nil, &model.RejectionError{Reason: reason.ContentRejected, Message: "the message contains a bare CR or LF; use CRLF line endings"}
	case err != nil:
		return nil, fmt.Errorf("message: reading content: %w", err)
	case int64(buf.Len()) > limit:
		return nil, tooLarge(limit)
	case check.pendingCR:
		return nil, &model.RejectionError{Reason: reason.ContentRejected, Message: "the message ends with a bare CR"}
	case buf.Len() == 0:
		return nil, model.Invalid("content", "the message is empty")
	}
	return buf.Bytes(), nil
}

// rawHeader is what SubmitMessage needs from the header block.
type rawHeader struct {
	from                string
	subject             string
	listUnsubscribe     string
	listUnsubscribePost string
	hasMessageID        bool
	hasDate             bool
	hasBcc              bool
}

// singleHeaders are the fields RFC 5322 §3.6 allows at most once. A second
// copy could show one value to the reader and another to filters, or slip
// past the DKIM signature, so such messages are refused.
var singleHeaders = []string{
	"Date", "Sender", "Reply-To", "To", "Cc", "Message-Id", "In-Reply-To", "References", "Subject",
}

func parseRawHeader(raw []byte) (rawHeader, error) {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return rawHeader{}, model.Invalid("content", "malformed header block")
	}
	froms := msg.Header["From"]
	if len(froms) != 1 {
		return rawHeader{}, notAligned("the message must have exactly one From header")
	}
	list, err := mail.ParseAddressList(froms[0])
	if err != nil || len(list) != 1 {
		return rawHeader{}, notAligned("the From header must contain exactly one address")
	}
	from, err := model.NormalizeEmail(list[0].Address)
	if err != nil {
		return rawHeader{}, notAligned("the From header address is invalid")
	}
	for _, name := range singleHeaders {
		if len(msg.Header[name]) > 1 {
			return rawHeader{}, model.Invalid("content", "the message has more than one "+name+" header")
		}
	}
	return rawHeader{
		from:                from,
		subject:             msg.Header.Get("Subject"),
		listUnsubscribe:     msg.Header.Get("List-Unsubscribe"),
		listUnsubscribePost: msg.Header.Get("List-Unsubscribe-Post"),
		hasMessageID:        len(msg.Header["Message-Id"]) > 0,
		hasDate:             len(msg.Header["Date"]) > 0,
		hasBcc:              len(msg.Header["Bcc"]) > 0,
	}, nil
}

// prepareRaw returns the message to store: raw without its Bcc field (it
// would reveal the blind recipients to everyone) and with Message-ID and Date
// added when they are missing. Every other byte is kept unchanged.
func prepareRaw(raw []byte, hdr rawHeader, id model.MessageID, date time.Time) []byte {
	if !hdr.hasBcc && hdr.hasMessageID && hdr.hasDate {
		return raw
	}
	var buffer bytes.Buffer
	buffer.Grow(len(raw) + 128)
	if !hdr.hasMessageID {
		buffer.WriteString("Message-ID: <" + string(id) + "@" + model.EmailDomain(hdr.from) + ">\r\n")
	}
	if !hdr.hasDate {
		buffer.WriteString("Date: " + date.Format(time.RFC1123Z) + "\r\n")
	}
	end := bytes.Index(raw, []byte("\r\n\r\n"))
	if end < 0 {
		end = len(raw) // a message without a body
	} else {
		end += 2
	}
	skipping := false
	for rest := raw[:end]; len(rest) > 0; {
		line := rest
		if i := bytes.Index(rest, []byte("\r\n")); i >= 0 {
			line = rest[:i+2]
		}
		rest = rest[len(line):]
		if line[0] != ' ' && line[0] != '\t' {
			name, _, _ := bytes.Cut(line, []byte(":"))
			skipping = strings.EqualFold(strings.TrimRight(string(name), " \t"), "Bcc")
		}
		if !skipping {
			buffer.Write(line)
		}
	}
	buffer.Write(raw[end:])
	return buffer.Bytes()
}

type canonicalSubmit struct {
	MailFrom string   `json:"mail_from"`
	RcptTo   []string `json:"rcpt_to"`
	Stream   string   `json:"stream"`
	Content  string   `json:"content_sha256"`
}

// SubmitMessage accepts a raw RFC 5322 message (SMTP submission). The bytes
// are stored unchanged except that a Bcc field is removed and a missing
// Message-ID or Date is added; CRLF framing, the size limit, the From header
// and single-instance headers are checked here, every other rule is a policy
// gate.
func (s *Service) SubmitMessage(ctx context.Context, env Envelope, body io.Reader) (Result, error) {
	stream, err := normalizeStream(env.Stream)
	if err != nil {
		return Result{}, err
	}
	principal, err := s.d.Authorize(ctx, model.StreamScope(stream))
	if err != nil {
		return Result{}, err
	}
	return s.submitRaw(ctx, principal, env, body, nil)
}

// fromCheck refuses a message whose From header address the sender may not
// use.
type fromCheck func(ctx context.Context, from string) error

// submitRaw validates and accepts a raw message for principal. checkFrom,
// when set, runs on the From header address before the policy gates.
func (s *Service) submitRaw(ctx context.Context, principal model.Principal, env Envelope, body io.Reader, checkFrom fromCheck) (Result, error) {
	stream, err := normalizeStream(env.Stream)
	if err != nil {
		return Result{}, err
	}
	if err := model.ValidateIdempotencyKey(env.IdempotencyKey); err != nil {
		return Result{}, fmt.Errorf("message: %w", err)
	}
	mailFrom, err := model.NormalizeEmail(strings.TrimSpace(env.MailFrom))
	if err != nil {
		return Result{}, model.Invalid("mail_from", "must be a valid address")
	}
	rcpts, err := normalizeRecipients(map[model.RecipientType][]string{model.RecipientEnvelope: env.RcptTo},
		[]model.RecipientType{model.RecipientEnvelope})
	if err != nil {
		return Result{}, err
	}
	raw, err := readRaw(body, s.d.MaxMessageBytes)
	if err != nil {
		return Result{}, err
	}
	hdr, err := parseRawHeader(raw)
	if err != nil {
		return Result{}, err
	}
	if checkFrom != nil {
		if err := checkFrom(ctx, hdr.from); err != nil {
			return Result{}, err
		}
	}
	sum := sha256.Sum256(raw)
	addrs := make([]string, len(rcpts))
	for i, r := range rcpts {
		addrs[i] = r.email
	}
	hash, err := hashOf(canonicalSubmit{MailFrom: mailFrom, RcptTo: addrs, Stream: string(stream), Content: hex.EncodeToString(sum[:])})
	if err != nil {
		return Result{}, err
	}
	in := intake{
		principal: principal, source: sourceFor(principal, true), stream: stream, key: env.IdempotencyKey, hash: hash,
		from: mailFrom, recipients: rcpts, subject: hdr.subject,
		policy: policy.Input{
			Principal: principal, Stream: stream, From: hdr.from, EnvelopeFrom: mailFrom,
			ListUnsubscribe: hdr.listUnsubscribe, ListUnsubscribePost: hdr.listUnsubscribePost,
		},
		content: func(id model.MessageID, now time.Time) []byte { return prepareRaw(raw, hdr, id, now) },
	}
	return s.accept(ctx, &in)
}
