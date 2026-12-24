package smtpd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clientip"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// CredentialAuthenticator is the part of corev1connect.CredentialServiceClient
// the server uses.
type CredentialAuthenticator interface {
	Authenticate(ctx context.Context, req *connect.Request[corev1.AuthenticateRequest]) (*connect.Response[corev1.AuthenticateResponse], error)
	AuthenticateMailbox(ctx context.Context, req *connect.Request[corev1.AuthenticateMailboxRequest]) (*connect.Response[corev1.AuthenticateMailboxResponse], error)
}

// maxAddressLen is the RFC 5321 path limit.
const maxAddressLen = 254

// Supported SASL mechanisms (docs/SMTP.md §1).
const (
	mechPlain = "PLAIN"
	mechLogin = "LOGIN"
)

type backend struct {
	srv *Server
	// relay marks the mailbox relay listener: its sessions are authorized by
	// the client certificate verified in the TLS handshake, never by AUTH.
	relay bool
}

// NewSession implements smtp.Backend. It is called on EHLO/HELO, and again
// after STARTTLS, so authentication never survives the TLS upgrade.
func (b backend) NewSession(c *smtp.Conn) (smtp.Session, error) {
	sess := &session{srv: b.srv, conn: c, tracked: trackedOf(c.Conn()), clientIP: hostOf(c.Conn().RemoteAddr()), relay: b.relay}
	if !b.relay {
		return sess, nil
	}
	// The handshake already refused every client without an allowed
	// certificate. Verify again, so a session can never start on the relay
	// without one even if the TLS configuration were changed by mistake.
	state, isTLS := c.TLSConnectionState()
	if !isTLS {
		return nil, errRelayTLSRequired
	}
	if _, err := b.srv.relay.Clients.Verify(&state); err != nil {
		return nil, errRelayClientRefused
	}
	// The certificate is the credential: lift the pre-AUTH limits.
	if sess.tracked != nil {
		sess.tracked.setAuthenticated(true)
	}
	b.srv.log.Debug("smtp relay session started")
	return sess, nil
}

// session is one SMTP session. key holds the authenticated credential, which
// is forwarded to the core on every call and never logged.
//
// go-smtp runs Data on its own goroutine for BDAT while the connection
// goroutine keeps calling Reset and Logout (RSET, QUIT, a closed socket), so
// the transaction state is guarded by mu, and Data works on a copy taken
// under it.
//
// go-smtp itself is not safe when a BDAT transfer is abandoned: its Data
// goroutine still reports into a per-connection field that the next BDAT
// command replaces, so a later transaction could receive the aborted one's
// result. A connection whose BDAT transfer did not run to its end is
// therefore closed (421) instead of starting another transaction.
type session struct {
	srv      *Server
	conn     *smtp.Conn
	tracked  *trackedConn
	clientIP string
	// relay marks a mailbox relay session: authorized by the client
	// certificate, it has no AUTH and no key.
	relay bool

	mu       sync.Mutex
	key      string
	keyID    string // credential holding a per-key connection slot
	from     string
	rcpts    []string
	messages int
	bdat     int  // BDAT transfers whose Data call has not returned
	aborted  bool // a BDAT transfer ended before its last chunk
}

var _ smtp.AuthSession = (*session)(nil)

func (s *session) isTLS() bool {
	_, ok := s.conn.TLSConnectionState()
	return ok
}

// AuthMechanisms offers PLAIN and LOGIN, and nothing before TLS or on the
// relay (which has no AUTH).
func (s *session) AuthMechanisms() []string {
	if s.relay || !s.isTLS() {
		return nil
	}
	return []string{mechPlain, mechLogin}
}

// Auth starts a SASL exchange.
func (s *session) Auth(mech string) (sasl.Server, error) {
	if s.relay {
		return nil, errAuthMech
	}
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
// through the core. Two kinds of login are accepted: an smtp key
// (concord_smtp_<keyid> and its secret) and a mailbox address with one of
// its app passwords (docs/SMTP.md, "Mail clients").
//
// The attempt is counted against the client address before the core is
// asked (Lockout.Reserve), so parallel connections cannot exceed the
// failure limit; it is taken back when the key is valid or the core could
// not be reached.
func (s *session) authenticate(username, password string) error {
	if !s.srv.lockout.Reserve(s.clientIP) {
		s.srv.metrics.auth("locked")
		return errAuthLocked
	}
	key, principal, err := s.resolve(username, password)
	switch {
	case errors.Is(err, errAuthTempFail):
		s.srv.lockout.Release(s.clientIP)
		return err
	case err != nil:
		return s.authFailed(principal)
	}
	s.srv.lockout.Release(s.clientIP)
	id := principalID(principal)
	if !s.srv.keyConns.acquire(id) {
		s.srv.metrics.auth("key_busy")
		return errKeyBusy
	}
	s.mu.Lock()
	if s.keyID != "" {
		s.srv.keyConns.release(s.keyID)
	}
	s.key, s.keyID = key, id
	s.mu.Unlock()
	if s.tracked != nil {
		s.tracked.setAuthenticated(true)
	}
	s.srv.metrics.auth("success")
	s.srv.log.Debug("smtp auth succeeded", logIdentity(principal)...)
	return nil
}

// resolve rebuilds the key and resolves it through the core. A refused key
// returns errAuthInvalid (with the principal when the core knew the key), a
// core failure errAuthTempFail.
func (s *session) resolve(username, password string) (string, *corev1.Principal, error) {
	var key string
	mailbox := strings.Contains(username, "@")
	if mailbox {
		if len(username) > maxAddressLen || !authn.ValidAppPassword(password) {
			return "", nil, errAuthInvalid
		}
		key = authn.MailboxBearer(username, password)
	} else {
		if kind, _, err := authn.ParsePrefix(username); err != nil || kind != authn.KindSMTP {
			return "", nil, errAuthInvalid
		}
		key = username + "_" + password
		if _, err := authn.Parse(key); err != nil {
			return "", nil, errAuthInvalid
		}
	}
	ctx, cancel := context.WithTimeout(clientip.With(s.srv.baseCtx, s.clientIP), s.srv.opts.AuthTimeout)
	defer cancel()
	principal, err := s.authenticateKey(ctx, key, mailbox)
	if err != nil {
		// A key used from an address outside the organization's allowlist
		// gets the answer of a wrong key, for good.
		if r, _, ok := reason.FromError(err); ok && (r == reason.Unauthenticated || r == reason.IPNotAllowed) {
			return "", nil, errAuthInvalid
		}
		s.srv.metrics.auth("error")
		s.srv.log.Warn("smtp auth: core unavailable", "reason", errorReply(err).Code)
		return "", nil, errAuthTempFail
	}
	wantKind := corev1.CredentialKind_CREDENTIAL_KIND_SMTP
	if mailbox {
		wantKind = corev1.CredentialKind_CREDENTIAL_KIND_MAILBOX
	}
	if principal.GetKind() != wantKind || principal.GetOrgId() == "" || principalID(principal) == "" {
		return "", principal, errAuthInvalid
	}
	return key, principal, nil
}

// authenticateKey asks the core for the principal of key. A mailbox login
// uses AuthenticateMailbox, the only authentication RPC that accepts an app
// password.
func (s *session) authenticateKey(ctx context.Context, key string, mailbox bool) (*corev1.Principal, error) {
	if mailbox {
		req := connect.NewRequest(&corev1.AuthenticateMailboxRequest{})
		authn.SetBearerToken(req.Header(), key)
		resp, err := s.srv.creds.AuthenticateMailbox(ctx, req)
		if err != nil {
			return nil, err //nolint:wrapcheck // classified by the caller with reason.FromError
		}
		return resp.Msg.GetPrincipal(), nil
	}
	req := connect.NewRequest(&corev1.AuthenticateRequest{})
	authn.SetBearerToken(req.Header(), key)
	resp, err := s.srv.creds.Authenticate(ctx, req)
	if err != nil {
		return nil, err //nolint:wrapcheck // classified by the caller with reason.FromError
	}
	return resp.Msg.GetPrincipal(), nil
}

// logIdentity is what a log line says about the caller: the ID of a key (an
// identifier, not a secret) or, for a mailbox login, only its kind. App
// password IDs and mailbox addresses are never logged.
func logIdentity(p *corev1.Principal) []any {
	if id := p.GetCredentialId(); id != "" {
		return []any{"credential_id", id}
	}
	return []any{"principal_kind", "mailbox"}
}

// principalID is what holds a per-key connection slot: the smtp key of the
// principal, or the app password of a mailbox login.
func principalID(p *corev1.Principal) string {
	if id := p.GetCredentialId(); id != "" {
		return id
	}
	return p.GetDeviceCredentialId()
}

// authFailed reports a failed attempt (already counted by Reserve) and
// returns the generic 535 reply (the same for every cause).
func (s *session) authFailed(p *corev1.Principal) error {
	s.srv.metrics.auth("failure")
	if p != nil {
		s.srv.log.Info("smtp auth refused: not an smtp key", logIdentity(p)...)
	}
	if s.srv.lockout.Locked(s.clientIP) {
		s.srv.log.Warn("smtp auth lockout engaged")
	}
	return errAuthInvalid
}

// authorizedLocked reports whether the session may submit mail: it has
// authenticated with AUTH, or it is a relay session (authorized by its client
// certificate). s.mu must be held.
func (s *session) authorizedLocked() bool { return s.relay || s.key != "" }

// Mail sets the envelope sender. AUTH is required first: the server never
// relays for unauthenticated clients.
func (s *session) Mail(from string, _ *smtp.MailOptions) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case !s.authorizedLocked():
		return errAuthRequired
	case s.aborted:
		return errTransferAborted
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
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.authorizedLocked() {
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
//
// For BDAT, go-smtp calls Data on its own goroutine, so the session state is
// copied under the lock first and never touched again here.
func (s *session) Data(body io.Reader) error {
	_, bdat := body.(*io.PipeReader)
	s.mu.Lock()
	if bdat && s.authorizedLocked() && (s.from == "" || len(s.rcpts) == 0) {
		// go-smtp starts this goroutine only after MAIL and RCPT, so an empty
		// envelope means the transaction was reset before the transfer began:
		// a zero-length chunk is not synchronized with the connection
		// goroutine, and RSET can win the race. Treat it as abandoned.
		s.abandonLocked()
	}
	key, authorized, aborted := s.key, s.authorizedLocked(), s.aborted
	env := &corev1.SubmitEnvelope{MailFrom: s.from, RcptTo: slices.Clone(s.rcpts)}
	if authorized && !aborted {
		s.messages++
		if bdat {
			s.bdat++
		}
	}
	s.mu.Unlock()
	switch {
	case !authorized:
		return errAuthRequired
	case aborted:
		return errTransferAborted
	}
	s.srv.data.begin()
	defer s.srv.data.end()
	// The whole transfer, however steadily the client trickles bytes, ends
	// by the submit timeout.
	until := time.Now().Add(s.srv.opts.SubmitTimeout)
	if s.tracked != nil {
		s.tracked.beginData(until)
		defer s.tracked.endData(until)
	}
	start := s.srv.clock.Now()
	ctx, cancel := context.WithDeadline(clientip.With(s.srv.baseCtx, s.clientIP), until)
	defer cancel()
	ctx, span := s.srv.tracer.Start(ctx, "smtp.DATA")
	defer span.End()

	in := &deadlineReader{r: body, conn: s.conn.Conn(), timeout: s.srv.opts.DataTimeout, until: until}
	if bdat {
		defer func() {
			s.mu.Lock()
			s.bdat--
			s.aborted = s.aborted || !in.eof
			s.mu.Unlock()
		}()
	}
	resp, err := s.srv.submit(ctx, s.upstreamOpener(key), env, in)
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
	s.recordMessage(ctx, reply.Code, start)
	s.srv.log.Info("smtp message processed", "smtp_code", reply.Code, "message_id", messageID, "recipients", len(env.GetRcptTo()))
	return reply
}

// upstreamOpener picks the core call for the session: the relay port streams
// to the relay service, the public ports to SubmitMessage with the
// authenticated credential.
func (s *session) upstreamOpener(key string) openUpstream {
	if s.relay {
		return s.srv.openRelay
	}
	return s.srv.openSubmit(key)
}

// recordMessage counts one processed message on the metrics of its listener.
func (s *session) recordMessage(ctx context.Context, code int, start time.Time) {
	if s.relay {
		s.srv.metrics.relayMessage(ctx, code)
		return
	}
	s.srv.metrics.message(ctx, code, s.srv.clock.Now().Sub(start))
}

// Reset clears the transaction. A BDAT transfer still running or abandoned
// ends the connection (see session).
func (s *session) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.from, s.rcpts = "", nil
	if s.bdat > 0 || s.aborted {
		s.abandonLocked()
	}
}

// abandonLocked marks the connection's BDAT state unusable: no new
// transaction starts and the connection is closed at its next command.
// s.mu must be held.
func (s *session) abandonLocked() {
	s.aborted = true
	if s.tracked != nil {
		s.tracked.expire()
	}
}

// Logout drops the session's credential and its per-key connection slot.
func (s *session) Logout() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keyID != "" {
		s.srv.keyConns.release(s.keyID)
	}
	s.key, s.keyID, s.from, s.rcpts = "", "", "", nil
	if s.tracked != nil {
		s.tracked.setAuthenticated(false)
	}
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
	for _, recipient := range resp.GetRecipients() {
		if recipient.GetStatus() == corev1.RecipientStatus_RECIPIENT_STATUS_QUEUED {
			accepted++
			continue
		}
		r, ok := reason.Parse(recipient.GetReason())
		if !ok {
			r = reason.InvalidRecipient
			if recipient.GetStatus() == corev1.RecipientStatus_RECIPIENT_STATUS_SUPPRESSED {
				r = reason.Suppressed
			}
		}
		reply := ReplyFor(r, nil)
		if first == nil {
			first = reply
		}
		lines = append(lines, "<"+safeText(recipient.GetEmail(), maxAddressLen)+"> not accepted: "+reply.Message)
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
