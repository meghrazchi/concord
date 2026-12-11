package seedtest_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/mailimport/imaptest"
	"github.com/meghrazchi/concord/internal/seedtest"
)

type literal struct{ *bytes.Reader }

func (l literal) Size() int64 { return int64(l.Len()) }

func appendMessage(t *testing.T, server *imaptest.Server, folder, subject, authResults string) {
	t.Helper()
	body := "From: seed-tx@concord.example\r\nSubject: " + subject + "\r\n"
	if authResults != "" {
		body += "Authentication-Results: " + authResults + "\r\n"
	}
	body += "\r\nhello\r\n"
	_, err := server.User.Append(folder, literal{bytes.NewReader([]byte(body))}, &imap.AppendOptions{})
	require.NoError(t, err)
}

func openSeed(t *testing.T, server *imaptest.Server, password string) (seedtest.Mailbox, error) {
	t.Helper()
	dialer := seedtest.IMAPDialer{TLSConfig: server.ClientTLS, DialTimeout: 5 * time.Second}
	return dialer.Open(t.Context(), seedtest.Seed{Name: "gmail", IMAPAddress: server.Address, Username: "seed", Password: password})
}

func TestIMAPMailboxFindsReadsAndDeletes(t *testing.T) {
	t.Parallel()
	server := imaptest.Start(t, imaptest.Options{Username: "seed", Password: "pw", TLS: true, Folders: []string{"Junk"}})
	appendMessage(t, server, "INBOX", "Concord seed test seed-tx-aaaa", passingHeader)
	appendMessage(t, server, "Junk", "Concord seed test seed-mkt-bbbb", "")

	mailbox, err := openSeed(t, server, "pw")
	require.NoError(t, err)
	defer mailbox.Close()

	folders, err := mailbox.Folders(t.Context())
	require.NoError(t, err)
	names := make([]string, 0, len(folders))
	for _, folder := range folders {
		names = append(names, folder.Name)
	}
	assert.ElementsMatch(t, []string{"INBOX", "Junk"}, names)

	found, err := mailbox.Find(t.Context(), "INBOX", "seed-tx-aaaa")
	require.NoError(t, err)
	assert.Equal(t, passingHeader, found.Header.Get("Authentication-Results"))
	assert.Equal(t, "seed-tx@concord.example", found.Header.Get("From"))

	_, err = mailbox.Find(t.Context(), "INBOX", "seed-mkt-bbbb")
	require.ErrorIs(t, err, seedtest.ErrNotFound, "the tag is looked up per folder")
	_, err = mailbox.Find(t.Context(), "Junk", "seed-mkt-bbbb")
	require.NoError(t, err)

	require.NoError(t, mailbox.Delete(t.Context(), "INBOX", found))
	_, err = mailbox.Find(t.Context(), "INBOX", "seed-tx-aaaa")
	require.ErrorIs(t, err, seedtest.ErrNotFound, "the message is gone after Delete")

	_, err = mailbox.Find(t.Context(), "Nowhere", "x")
	require.Error(t, err)
	assert.Error(t, mailbox.Delete(t.Context(), "Nowhere", found))
}

func TestIMAPDialerRefusalsNeverContainThePassword(t *testing.T) {
	t.Parallel()
	server := imaptest.Start(t, imaptest.Options{Username: "seed", Password: "right-password", TLS: true})
	_, err := openSeed(t, server, "wrong-password")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "wrong-password")
	assert.Contains(t, err.Error(), "sign in failed")

	dialer := seedtest.IMAPDialer{DialTimeout: time.Second}
	_, err = dialer.Open(t.Context(), seedtest.Seed{Name: "x", IMAPAddress: server.Address, Username: "seed", Password: "p"})
	require.ErrorContains(t, err, "TLS handshake", "an untrusted certificate is refused")
	_, err = dialer.Open(t.Context(), seedtest.Seed{Name: "x", IMAPAddress: "bad-address", Username: "seed", Password: "p"})
	require.ErrorContains(t, err, "not host:port")
	_, err = dialer.Open(t.Context(), seedtest.Seed{Name: "x", IMAPAddress: "127.0.0.1:1", Username: "seed", Password: "p"})
	assert.ErrorContains(t, err, "connect to")
}

func TestRunEndToEndOverIMAP(t *testing.T) {
	t.Parallel()
	server := imaptest.Start(t, imaptest.Options{Username: "seed", Password: "pw", TLS: true, Folders: []string{"Junk"}})
	// The sender delivers the message into the memory server, as a provider would.
	deliver := senderFunc(func(_ context.Context, message seedtest.Outgoing) error {
		folder := "INBOX"
		if message.Pool.Name == "mkt" {
			folder = "Junk"
		}
		appendMessage(t, server, folder, "Concord seed test "+message.Tag, passingHeader)
		return nil
	})
	config := baseConfig()
	config.Seeds = []seedtest.Seed{{Name: "gmail", Address: "seed@gmail.example", IMAPAddress: server.Address, Username: "seed", Password: "pw"}}
	config.MaxBadFraction = 1
	runner := seedtest.Runner{Sender: deliver, Open: seedtest.IMAPDialer{TLSConfig: server.ClientTLS}.Open}
	report, err := runner.Run(t.Context(), config)
	require.NoError(t, err)
	assert.Equal(t, "inbox", report.Pools[0].Seeds[0].Folder)
	assert.Equal(t, "spam", report.Pools[1].Seeds[0].Folder)
	assert.True(t, report.Pools[0].Seeds[0].Deleted)
	assert.True(t, report.Passed, report.Failures)
}

type senderFunc func(context.Context, seedtest.Outgoing) error

func (f senderFunc) Send(ctx context.Context, message seedtest.Outgoing) error {
	return f(ctx, message)
}

// smtpBackend accepts one credential and keeps the submitted messages.
type smtpBackend struct {
	mu       sync.Mutex
	messages []string
	rcpts    []string
}

type smtpSession struct {
	backend *smtpBackend
	authed  bool
}

func (b *smtpBackend) NewSession(*gosmtp.Conn) (gosmtp.Session, error) {
	return &smtpSession{backend: b}, nil
}
func (s *smtpSession) AuthMechanisms() []string { return []string{sasl.Plain} }
func (s *smtpSession) Auth(string) (sasl.Server, error) {
	return sasl.NewPlainServer(func(_, user, pass string) error {
		if user != "tx-user" || pass != "tx-pass" {
			return gosmtp.ErrAuthFailed
		}
		s.authed = true
		return nil
	}), nil
}

func (s *smtpSession) Mail(string, *gosmtp.MailOptions) error {
	if !s.authed {
		return gosmtp.ErrAuthRequired
	}
	return nil
}

func (s *smtpSession) Rcpt(to string, _ *gosmtp.RcptOptions) error {
	if strings.HasPrefix(to, "refuse@") {
		return &gosmtp.SMTPError{Code: 550, EnhancedCode: gosmtp.EnhancedCode{5, 1, 1}, Message: "no such user"}
	}
	s.backend.mu.Lock()
	s.backend.rcpts = append(s.backend.rcpts, to)
	s.backend.mu.Unlock()
	return nil
}

func (s *smtpSession) Data(r io.Reader) error {
	body, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if strings.Contains(string(body), "refuse-data") {
		return &gosmtp.SMTPError{Code: 550, EnhancedCode: gosmtp.EnhancedCode{5, 7, 1}, Message: "policy"}
	}
	s.backend.mu.Lock()
	s.backend.messages = append(s.backend.messages, string(body))
	s.backend.mu.Unlock()
	return nil
}
func (s *smtpSession) Reset()        {}
func (s *smtpSession) Logout() error { return nil }

func startSubmission(t *testing.T, implicit bool) (*smtpBackend, string, *tls.Config) {
	t.Helper()
	serverTLS := imaptest.Start(t, imaptest.Options{Username: "x", Password: "x", TLS: true})
	// Reuse the throwaway certificate of the IMAP test server.
	backend := &smtpBackend{}
	server := gosmtp.NewServer(backend)
	server.Domain = "127.0.0.1"
	server.ReadTimeout, server.WriteTimeout = 10*time.Second, 10*time.Second
	certificate := serverTLSConfig(t, serverTLS)
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	if implicit {
		listener = tls.NewListener(listener, certificate)
	} else {
		server.TLSConfig = certificate
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return backend, listener.Addr().String(), serverTLS.ClientTLS
}

// serverTLSConfig makes the server side of the certificate that clientTLS
// trusts: imaptest keeps it private, so a second server shares it through
// ShareCertificate and only the client configuration is needed here.
func serverTLSConfig(t *testing.T, imapServer *imaptest.Server) *tls.Config {
	t.Helper()
	return imapServer.ServerTLS()
}

func TestSMTPSenderSubmitsOverBothTLSModes(t *testing.T) {
	t.Parallel()
	for name, implicit := range map[string]bool{"STARTTLS": false, "implicit TLS": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend, address, clientTLS := startSubmission(t, implicit)
			sender := &seedtest.SMTPSender{
				Address: address, ImplicitTLS: implicit, TLSConfig: clientTLS,
				Credentials: map[string]seedtest.SubmissionCredential{"mkt": {Username: "tx-user", Password: "tx-pass"}},
				Now:         func() time.Time { return time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC) },
			}
			err := sender.Send(t.Context(), seedtest.Outgoing{
				Pool: seedtest.Pool{Name: "mkt", Stream: "marketing"}, From: "seed-mkt@concord.example",
				To: []string{"a@gmail.example", "b@yahoo.example"}, Tag: "seed-mkt-0123", Stream: "marketing",
			})
			require.NoError(t, err)
			require.Len(t, backend.messages, 1)
			message := backend.messages[0]
			assert.Contains(t, message, "Subject: Concord seed test seed-mkt-0123")
			assert.Contains(t, message, "X-Concord-Stream: marketing")
			assert.Contains(t, message, "X-Concord-Idempotency-Key: seed-mkt-0123")
			assert.Contains(t, message, "Message-ID: <seed-mkt-0123@concord.example>")
			assert.Contains(t, message, "Date: Fri, 11 Dec 2026 10:00:00 +0000")
			assert.NotContains(t, strings.ReplaceAll(message, "\r\n", ""), "\n", "no bare LF")
			assert.Equal(t, []string{"a@gmail.example", "b@yahoo.example"}, backend.rcpts)
		})
	}
}

func TestSMTPSenderTransactionalHasNoStreamHeader(t *testing.T) {
	t.Parallel()
	backend, address, clientTLS := startSubmission(t, false)
	sender := &seedtest.SMTPSender{
		Address: address, TLSConfig: clientTLS,
		Credentials: map[string]seedtest.SubmissionCredential{"tx": {Username: "tx-user", Password: "tx-pass"}},
	}
	require.NoError(t, sender.Send(t.Context(), seedtest.Outgoing{
		Pool: seedtest.Pool{Name: "tx"}, From: "seed-tx@concord.example", To: []string{"a@gmail.example"}, Tag: "seed-tx-1", Stream: "transactional",
	}))
	assert.NotContains(t, backend.messages[0], "X-Concord-Stream")
}

func TestSMTPSenderFailures(t *testing.T) {
	t.Parallel()
	_, address, clientTLS := startSubmission(t, false)
	good := map[string]seedtest.SubmissionCredential{"tx": {Username: "tx-user", Password: "tx-pass"}}
	message := seedtest.Outgoing{Pool: seedtest.Pool{Name: "tx"}, From: "seed-tx@concord.example", To: []string{"a@gmail.example"}, Tag: "seed-tx-1"}
	cases := map[string]struct {
		sender  seedtest.SMTPSender
		message seedtest.Outgoing
		want    string
	}{
		"no credential for the pool": {seedtest.SMTPSender{Address: address, TLSConfig: clientTLS}, message, "no submission credential for pool tx"},
		"wrong password": {seedtest.SMTPSender{
			Address: address, TLSConfig: clientTLS,
			Credentials: map[string]seedtest.SubmissionCredential{"tx": {Username: "tx-user", Password: "leaked-guess"}},
		}, message, "sign-in failed"},
		"bad address":  {seedtest.SMTPSender{Address: "nohostport", Credentials: good}, message, "not host:port"},
		"unreachable":  {seedtest.SMTPSender{Address: "127.0.0.1:1", Credentials: good}, message, "connect to the submission service"},
		"untrusted CA": {seedtest.SMTPSender{Address: address, Credentials: good}, message, "STARTTLS"},
		"recipient refused": {
			seedtest.SMTPSender{Address: address, TLSConfig: clientTLS, Credentials: good},
			seedtest.Outgoing{Pool: message.Pool, From: message.From, To: []string{"refuse@gmail.example"}, Tag: "t"},
			"refused a seed recipient",
		},
		"message refused": {
			seedtest.SMTPSender{Address: address, TLSConfig: clientTLS, Credentials: good},
			seedtest.Outgoing{Pool: message.Pool, From: message.From, To: message.To, Tag: "refuse-data"},
			"refused the message",
		},
	}
	for name, tc := range cases {
		err := tc.sender.Send(t.Context(), tc.message)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), tc.want, name)
		assert.NotContains(t, err.Error(), "leaked-guess", name)
		assert.NotContains(t, err.Error(), "tx-pass", name)
	}
}
