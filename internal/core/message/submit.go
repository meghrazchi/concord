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
	return rawHeader{
		from:                from,
		subject:             msg.Header.Get("Subject"),
		listUnsubscribe:     msg.Header.Get("List-Unsubscribe"),
		listUnsubscribePost: msg.Header.Get("List-Unsubscribe-Post"),
	}, nil
}

type canonicalSubmit struct {
	MailFrom string   `json:"mail_from"`
	RcptTo   []string `json:"rcpt_to"`
	Stream   string   `json:"stream"`
	Content  string   `json:"content_sha256"`
}

// SubmitMessage accepts a raw RFC 5322 message (SMTP submission). The bytes
// are stored unchanged; only CRLF framing, the size limit and the From
// header are checked here, every other rule is a policy gate.
func (s *Service) SubmitMessage(ctx context.Context, env Envelope, body io.Reader) (Result, error) {
	stream, err := normalizeStream(env.Stream)
	if err != nil {
		return Result{}, err
	}
	p, err := s.d.Authorize(ctx, model.StreamScope(stream))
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
		principal: p, source: sourceFor(p, true), stream: stream, key: env.IdempotencyKey, hash: hash,
		from: mailFrom, recipients: rcpts, subject: hdr.subject,
		policy: policy.Input{
			Principal: p, Stream: stream, From: hdr.from, EnvelopeFrom: mailFrom,
			ListUnsubscribe: hdr.listUnsubscribe, ListUnsubscribePost: hdr.listUnsubscribePost,
		},
		content: func(model.MessageID, time.Time) []byte { return raw },
	}
	return s.accept(ctx, &in)
}
