package smtpd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// CredentialAuthenticator is the part of corev1connect.CredentialServiceClient
// the server uses.
type CredentialAuthenticator interface {
	Authenticate(ctx context.Context, req *connect.Request[corev1.AuthenticateRequest]) (*connect.Response[corev1.AuthenticateResponse], error)
}

// maxAddressLen is the RFC 5321 path limit.
const maxAddressLen = 254

// Supported SASL mechanisms (docs/SMTP.md §1).
const (
	mechPlain = "PLAIN"
	mechLogin = "LOGIN"
)

type backend struct{ srv *Server }

// NewSession implements smtp.Backend. It is called on EHLO/HELO, and again
// after STARTTLS, so authentication never survives the TLS upgrade.
func (b backend) NewSession(c *smtp.Conn) (smtp.Session, error) {
	ip := ""
	if addr := c.Conn().RemoteAddr(); addr != nil {
		if host, _, err := net.SplitHostPort(addr.String()); err == nil {
			ip = host
		}
	}
	return &session{srv: b.srv, conn: c, tracked: trackedOf(c.Conn()), clientIP: ip}, nil
}

// session is one SMTP session. key holds the authenticated credential, which
// is forwarded to the core on every call and never logged.
type session struct {
	srv      *Server
	conn     *smtp.Conn
	tracked  *trackedConn
	clientIP string

	key      string
	from     string
	rcpts    []string
	messages int
}

var _ smtp.AuthSession = (*session)(nil)

func (s *session) isTLS() bool {
	_, ok := s.conn.TLSConnectionState()
	return ok
}

// AuthMechanisms offers PLAIN and LOGIN, and nothing before TLS.
func (s *session) AuthMechanisms() []string {
	if !s.isTLS() {
		return nil
	}
	return []string{mechPlain, mechLogin}
}

// Auth starts a SASL exchange.
func (s *session) Auth(mech string) (sasl.Server, error) {
	if !s.isTLS() {
		return nil, errTLSRequired
	}
	switch strings.ToUpper(mech) {
	case mechPlain:
		return sasl.NewPlainServer(func(identity, username, password string) error {
			if identity != "" && identity != username {
				return s.authFailed(nil)
			}
			return s.authenticate(username, password)
		}), nil
	case mechLogin:
		return &loginServer{authenticate: s.authenticate}, nil
	default:
		return nil, errAuthMech
	}
}

// authenticate rebuilds the key from username and password and resolves it
// through the core. Only smtp keys are accepted.
func (s *session) authenticate(username, password string) error {
	if s.srv.lockout.Locked(s.clientIP) {
		s.srv.metrics.auth("locked")
		return errAuthLocked
	}
	if kind, _, err := authn.ParsePrefix(username); err != nil || kind != authn.KindSMTP {
		return s.authFailed(nil)
	}
	key := username + "_" + password
	if _, err := authn.Parse(key); err != nil {
		return s.authFailed(nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.srv.opts.AuthTimeout)
	defer cancel()
	req := connect.NewRequest(&corev1.AuthenticateRequest{})
	authn.SetBearerToken(req.Header(), key)
	resp, err := s.srv.creds.Authenticate(ctx, req)
	if err != nil {
		if r, _, ok := reason.FromError(err); ok && r == reason.Unauthenticated {
			return s.authFailed(nil)
		}
		s.srv.metrics.auth("error")
		s.srv.log.Warn("smtp auth: core unavailable", "reason", errorReply(err).Code)
		return errAuthTempFail
	}
	p := resp.Msg.GetPrincipal()
	if p.GetKind() != corev1.CredentialKind_CREDENTIAL_KIND_SMTP || p.GetOrgId() == "" {
		return s.authFailed(p)
	}
	s.key = key
	s.srv.metrics.auth("success")
	s.srv.log.Debug("smtp auth succeeded", "credential_id", p.GetCredentialId())
	return nil
}

// authFailed records a failed attempt for the client address and returns the
// generic 535 reply (the same for every cause).
func (s *session) authFailed(p *corev1.Principal) error {
	locked := s.srv.lockout.Fail(s.clientIP)
	s.srv.metrics.auth("failure")
	if p != nil {
		s.srv.log.Info("smtp auth refused: not an smtp key", "credential_id", p.GetCredentialId())
	}
	if locked {
		s.srv.log.Warn("smtp auth lockout engaged")
	}
	return errAuthInvalid
}

// Mail sets the envelope sender. AUTH is required first: the server never
// relays for unauthenticated clients.
func (s *session) Mail(from string, _ *smtp.MailOptions) error {
	switch {
	case s.key == "":
		return errAuthRequired
	case s.messages >= s.srv.opts.MaxMessagesPerConn:
		return errTooManyMsgs
	case from == "":
		return errNullSender
	case len(from) > maxAddressLen || !strings.Contains(from, "@"):
		return errBadSender
	}
	s.from = from
	return nil
}

// Rcpt adds an envelope recipient (go-smtp enforces the recipient limit).
func (s *session) Rcpt(to string, _ *smtp.RcptOptions) error {
	if s.key == "" {
		return errAuthRequired
	}
	if len(to) > maxAddressLen || !strings.Contains(to, "@") {
		return errBadRecipient
	}
	s.rcpts = append(s.rcpts, to)
	return nil
}

// Data streams the message to the core and returns its reply. A nil return
// is never used: success is a 250 reply carrying the message ID.
func (s *session) Data(r io.Reader) error {
	if s.key == "" {
		return errAuthRequired
	}
	if s.tracked != nil {
		s.tracked.setBusy(true)
		defer s.tracked.setBusy(false)
	}
	s.messages++
	start := s.srv.clock.Now()
	ctx, cancel := context.WithTimeout(context.Background(), s.srv.opts.SubmitTimeout)
	defer cancel()
	ctx, span := s.srv.tracer.Start(ctx, "smtp.DATA")
	defer span.End()

	env := &corev1.SubmitEnvelope{MailFrom: s.from, RcptTo: slices.Clone(s.rcpts)}
	in := &deadlineReader{r: r, conn: s.conn.Conn(), timeout: s.srv.opts.DataTimeout}
	resp, err := s.srv.submit(ctx, s.key, env, in)
	var reply *smtp.SMTPError
	var messageID string
	if err != nil {
		reply = errorReply(err)
		span.RecordError(errors.New("submission refused"))
		span.SetStatus(codes.Error, "submission refused")
	} else {
		reply, messageID = dataReply(resp)
	}
	span.SetAttributes(attribute.Int("smtp.code", reply.Code), attribute.String("concord.message_id", messageID))
	s.srv.metrics.message(ctx, reply.Code, s.srv.clock.Now().Sub(start))
	s.srv.log.Info("smtp message processed", "smtp_code", reply.Code, "message_id", messageID, "recipients", len(env.GetRcptTo()))
	return reply
}

// Reset clears the transaction.
func (s *session) Reset() {
	s.from = ""
	s.rcpts = nil
}

// Logout drops the session's credential.
func (s *session) Logout() error {
	s.key = ""
	s.Reset()
	return nil
}

// dataReply turns the core's per-recipient result into the DATA reply. When
// every recipient was refused the reply is the first refusal (for example
// 550 5.1.1 for SUPPRESSED); otherwise 250 with one line per refused
// recipient.
func dataReply(resp *corev1.SubmitMessageResponse) (*smtp.SMTPError, string) {
	id := safeText(resp.GetMessageId(), 64)
	accepted := 0
	var lines []string
	var first *smtp.SMTPError
	for _, rr := range resp.GetRecipients() {
		if rr.GetStatus() == corev1.RecipientStatus_RECIPIENT_STATUS_QUEUED {
			accepted++
			continue
		}
		r, ok := reason.Parse(rr.GetReason())
		if !ok {
			r = reason.InvalidRecipient
			if rr.GetStatus() == corev1.RecipientStatus_RECIPIENT_STATUS_SUPPRESSED {
				r = reason.Suppressed
			}
		}
		reply := ReplyFor(r, nil)
		if first == nil {
			first = reply
		}
		lines = append(lines, "<"+safeText(rr.GetEmail(), maxAddressLen)+"> not accepted: "+reply.Message)
	}
	if accepted == 0 && first != nil {
		return multiline(first.Code, first.EnhancedCode, append([]string{first.Message}, lines...)), id
	}
	msg := "Queued"
	if id != "" {
		msg = "Queued as " + id
	}
	return multiline(250, smtp.EnhancedCode{2, 0, 0}, append([]string{msg}, lines...)), id
}

// multiline builds a reply of several lines. go-smtp prints the enhanced code
// on the last line only, so it is prepended to the others here: RFC 2034
// requires it on every line, and clients read it from the first.
func multiline(code int, enh smtp.EnhancedCode, lines []string) *smtp.SMTPError {
	prefix := fmt.Sprintf("%d.%d.%d ", enh[0], enh[1], enh[2])
	for i := range len(lines) - 1 {
		lines[i] = prefix + lines[i]
	}
	return &smtp.SMTPError{Code: code, EnhancedCode: enh, Message: strings.Join(lines, "\n")}
}

// safeText keeps visible ASCII only and truncates to limit, so core-provided
// values cannot inject reply lines.
func safeText(s string, limit int) string {
	b := make([]byte, 0, min(len(s), limit))
	for i := 0; i < len(s) && len(b) < limit; i++ {
		if s[i] >= 0x21 && s[i] <= 0x7e {
			b = append(b, s[i])
		}
	}
	return string(b)
}

// loginServer is the server side of the obsolete LOGIN mechanism
// (draft-murchison-sasl-login): username and password are requested in turn.
type loginServer struct {
	authenticate func(username, password string) error
	step         int
	username     string
}

// Next implements sasl.Server.
func (l *loginServer) Next(response []byte) (challenge []byte, done bool, err error) {
	switch l.step {
	case 0:
		if response == nil {
			l.step = 1
			return []byte("Username:"), false, nil
		}
		l.username, l.step = string(response), 2
		return []byte("Password:"), false, nil
	case 1:
		l.username, l.step = string(response), 2
		return []byte("Password:"), false, nil
	case 2:
		l.step = 3
		return nil, true, l.authenticate(l.username, string(response))
	default:
		return nil, false, errAuthSyntax
	}
}
