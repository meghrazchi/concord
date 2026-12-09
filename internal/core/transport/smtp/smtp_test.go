package smtp_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/transport"
	"github.com/meghrazchi/concord/internal/core/transport/smtp"
)

// backend is an in-process relay: local parts "reject" and "later" are
// refused at RCPT; MAIL FROM "blocked@" and "tempfail@" are refused.
type backend struct {
	mu       sync.Mutex
	messages []string
	rcpts    []string
	failData *gosmtp.SMTPError
	user     string
}

type session struct {
	b      *backend
	authed bool
	rcpts  []string
}

func (b *backend) NewSession(*gosmtp.Conn) (gosmtp.Session, error) { return &session{b: b}, nil }

func (s *session) AuthMechanisms() []string { return []string{sasl.Plain} }

func (s *session) Auth(string) (sasl.Server, error) {
	return sasl.NewPlainServer(func(_, user, pass string) error {
		if user != "relay" || pass != "s3cret" {
			return gosmtp.ErrAuthFailed
		}
		s.authed = true
		return nil
	}), nil
}

func (s *session) Mail(from string, _ *gosmtp.MailOptions) error {
	if s.b.user != "" && !s.authed {
		return gosmtp.ErrAuthRequired
	}
	switch {
	case strings.HasPrefix(from, "blocked@"):
		return &gosmtp.SMTPError{Code: 550, EnhancedCode: gosmtp.EnhancedCode{5, 7, 1}, Message: "sender blocked"}
	case strings.HasPrefix(from, "tempfail@"):
		return &gosmtp.SMTPError{Code: 421, EnhancedCode: gosmtp.EnhancedCode{4, 3, 0}, Message: "try later"}
	}
	return nil
}

func (s *session) Rcpt(to string, _ *gosmtp.RcptOptions) error {
	switch {
	case strings.HasPrefix(to, "reject@"):
		return &gosmtp.SMTPError{Code: 550, EnhancedCode: gosmtp.EnhancedCode{5, 1, 1}, Message: "no such\tuser"}
	case strings.HasPrefix(to, "later@"):
		return &gosmtp.SMTPError{Code: 451, EnhancedCode: gosmtp.EnhancedCode{4, 2, 0}, Message: "mailbox busy"}
	}
	s.rcpts = append(s.rcpts, to)
	return nil
}

func (s *session) Data(r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if s.b.failData != nil {
		return s.b.failData
	}
	s.b.messages = append(s.b.messages, string(b))
	s.b.rcpts = append(s.b.rcpts, s.rcpts...)
	return nil
}

func (s *session) Reset()        { s.rcpts = nil }
func (s *session) Logout() error { return nil }

func selfSigned(t *testing.T) (server, client *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "relay.test"},
		DNSNames: []string{"relay.test"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	server = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12}
	client = &tls.Config{RootCAs: pool, ServerName: "relay.test", MinVersion: tls.VersionTLS12}
	return server, client
}

type relayServer struct {
	addr string
	be   *backend
}

func start(t *testing.T, mode smtp.TLSMode, serverTLS *tls.Config, user string) *relayServer {
	t.Helper()
	mailBackend := &backend{user: user}
	server := gosmtp.NewServer(mailBackend)
	server.Domain = "relay.test"
	server.AllowInsecureAuth = true
	server.ReadTimeout, server.WriteTimeout = 10*time.Second, 10*time.Second
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	switch mode {
	case smtp.TLSImplicit:
		listener = tls.NewListener(listener, serverTLS)
	case smtp.TLSStartTLS:
		server.TLSConfig = serverTLS
	case smtp.TLSNone:
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return &relayServer{addr: listener.Addr().String(), be: mailBackend}
}

const msg = "From: a@acme.com\r\nTo: b@example.org\r\nSubject: hi\r\n\r\nbody\r\n"

func TestNewValidation(t *testing.T) {
	t.Parallel()
	cases := map[string]smtp.Config{
		"no port":       {Addr: "relay"},
		"bad tls":       {Addr: "relay:25", TLS: "ssl"},
		"insecure auth": {Addr: "relay:25", Username: "u", Password: "p"},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := smtp.New(cfg)
			require.ErrorIs(t, err, model.ErrInvalid)
		})
	}
	_, err := smtp.New(smtp.Config{Addr: "relay:587", TLS: smtp.TLSStartTLS, Username: "u", Password: "p"})
	require.NoError(t, err)
}

func TestSendModes(t *testing.T) {
	t.Parallel()
	serverTLS, clientTLS := selfSigned(t)
	cases := []struct {
		mode smtp.TLSMode
		user string
	}{
		{smtp.TLSNone, ""},
		{smtp.TLSNone, "relay"},
		{smtp.TLSStartTLS, "relay"},
		{smtp.TLSImplicit, "relay"},
	}
	for _, tc := range cases {
		t.Run(string(tc.mode)+"/"+tc.user, func(t *testing.T) {
			t.Parallel()
			srv := start(t, tc.mode, serverTLS, tc.user)
			r, err := smtp.New(smtp.Config{
				Addr: srv.addr, TLS: tc.mode, Username: tc.user, Password: "s3cret", AllowInsecureAuth: true,
				HelloName: "core.test", TLSConfig: clientTLS,
			})
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			res, err := r.Send(ctx, transport.Envelope{
				From: "a@acme.com", To: []string{"b@example.org", "reject@example.org", "later@example.org"},
			}, []byte(msg))
			require.NoError(t, err)
			require.Len(t, res, 3)
			assert.Equal(t, transport.Result{Recipient: "b@example.org", Outcome: transport.OutcomeSent, Code: 250, Detail: "accepted by relay"}, res[0])
			assert.Equal(t, transport.OutcomeBounced, res[1].Outcome)
			assert.Equal(t, 550, res[1].Code)
			assert.Equal(t, "5.1.1", res[1].Enhanced)
			assert.Equal(t, "no such user", res[1].Detail)
			assert.True(t, res[1].HardBounce())
			assert.Equal(t, transport.OutcomeDeferred, res[2].Outcome)
			assert.Equal(t, 451, res[2].Code)
			srv.be.mu.Lock()
			defer srv.be.mu.Unlock()
			require.Len(t, srv.be.messages, 1)
			assert.Equal(t, msg, srv.be.messages[0])
			assert.Equal(t, []string{"b@example.org"}, srv.be.rcpts)
		})
	}
}

func newRelay(t *testing.T, addr string) *smtp.Relay {
	t.Helper()
	r, err := smtp.New(smtp.Config{Addr: addr, DialTimeout: 2 * time.Second})
	require.NoError(t, err)
	return r
}

func TestEnvelopeAndDataFailures(t *testing.T) {
	t.Parallel()
	srv := start(t, smtp.TLSNone, nil, "")
	relay := newRelay(t, srv.addr)
	recipients := []string{"b@example.org", "c@example.org"}

	res, err := relay.Send(t.Context(), transport.Envelope{From: "blocked@acme.com", To: recipients}, []byte(msg))
	require.NoError(t, err)
	require.Len(t, res, 2)
	for i, x := range res {
		assert.Equal(t, recipients[i], x.Recipient)
		assert.Equal(t, transport.OutcomeBounced, x.Outcome)
		assert.Equal(t, "5.7.1", x.Enhanced)
		assert.False(t, x.HardBounce())
	}

	res, err = relay.Send(t.Context(), transport.Envelope{From: "tempfail@acme.com", To: recipients}, []byte(msg))
	require.NoError(t, err)
	assert.Equal(t, transport.OutcomeDeferred, res[1].Outcome)

	res, err = relay.Send(t.Context(), transport.Envelope{From: "a@acme.com", To: []string{"reject@example.org"}}, []byte(msg))
	require.NoError(t, err)
	assert.Equal(t, transport.OutcomeBounced, res[0].Outcome)

	srv.be.mu.Lock()
	srv.be.failData = &gosmtp.SMTPError{Code: 554, EnhancedCode: gosmtp.EnhancedCode{5, 6, 0}, Message: "content refused"}
	srv.be.mu.Unlock()
	res, err = relay.Send(t.Context(), transport.Envelope{From: "a@acme.com", To: recipients}, []byte(msg))
	require.NoError(t, err)
	assert.Equal(t, transport.OutcomeBounced, res[0].Outcome)
	assert.Equal(t, 554, res[1].Code)
	assert.Equal(t, "c@example.org", res[1].Recipient)
}

func TestUnreachable(t *testing.T) {
	t.Parallel()
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	_, err = newRelay(t, addr).Send(t.Context(), transport.Envelope{From: "a@acme.com", To: []string{"b@x.org"}}, []byte(msg))
	require.ErrorIs(t, err, model.ErrUnavailable)
	require.ErrorIs(t, err, smtp.ErrUnreachable)

	_, err = newRelay(t, addr).Send(t.Context(), transport.Envelope{From: "a@acme.com"}, []byte(msg))
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestSessionFailures(t *testing.T) {
	t.Parallel()
	serverTLS, clientTLS := selfSigned(t)
	plain := start(t, smtp.TLSNone, nil, "relay")
	tlsSrv := start(t, smtp.TLSImplicit, serverTLS, "")
	cases := map[string]smtp.Config{
		"wrong password":       {Addr: plain.addr, Username: "relay", Password: "nope", AllowInsecureAuth: true},
		"starttls unsupported": {Addr: plain.addr, TLS: smtp.TLSStartTLS, TLSConfig: clientTLS},
		"untrusted cert":       {Addr: tlsSrv.addr, TLS: smtp.TLSImplicit},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, err := smtp.New(cfg)
			require.NoError(t, err)
			_, err = r.Send(t.Context(), transport.Envelope{From: "a@acme.com", To: []string{"b@x.org"}}, []byte(msg))
			require.ErrorIs(t, err, model.ErrUnavailable)
		})
	}
}

func TestAuthRequiredIsAReply(t *testing.T) {
	t.Parallel()
	srv := start(t, smtp.TLSNone, nil, "relay")
	res, err := newRelay(t, srv.addr).Send(t.Context(), transport.Envelope{From: "a@acme.com", To: []string{"b@x.org"}}, []byte(msg))
	require.NoError(t, err)
	assert.Equal(t, 502, res[0].Code)
	assert.Equal(t, transport.OutcomeBounced, res[0].Outcome)
}

func TestCanceledContext(t *testing.T) {
	t.Parallel()
	srv := start(t, smtp.TLSNone, nil, "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := newRelay(t, srv.addr).Send(ctx, transport.Envelope{From: "a@acme.com", To: []string{"b@x.org"}}, []byte(msg))
	require.ErrorIs(t, err, model.ErrUnavailable)
}
