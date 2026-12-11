package smtpd

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/emersion/go-smtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/platform/testnet"
)

const (
	relayToken     = "relay-service-token-0123456789abcdef"
	relayServerDNS = "concord-smtp-relay.test"
	stalwartID     = "spiffe://concord.test/ns/mail/sa/stalwart"
	stalwartDNS    = "stalwart.mail.svc"
)

// ---- in-memory PKI ----

// testCA is a certificate authority that exists only in memory.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T, name string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// leaf describes a certificate a testCA issues.
type leaf struct {
	dns, uris  []string
	commonName string
	usages     []x509.ExtKeyUsage // default: client authentication
	notBefore  time.Time          // default: an hour ago
	notAfter   time.Time          // default: in a day
}

func (authority *testCA) issue(t *testing.T, spec leaf) tls.Certificate {
	t.Helper()
	if spec.usages == nil {
		spec.usages = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	if spec.notBefore.IsZero() {
		spec.notBefore = time.Now().Add(-time.Hour)
	}
	if spec.notAfter.IsZero() {
		spec.notAfter = time.Now().Add(24 * time.Hour)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	uris := make([]*url.URL, 0, len(spec.uris))
	for _, raw := range spec.uris {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		uris = append(uris, u)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<60))
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: spec.commonName}, DNSNames: spec.dns, URIs: uris,
		NotBefore: spec.notBefore, NotAfter: spec.notAfter, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: spec.usages,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, authority.cert, &key.PublicKey, authority.key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func peer(t *testing.T, certs ...tls.Certificate) *tls.ConnectionState {
	t.Helper()
	state := &tls.ConnectionState{}
	for _, c := range certs {
		parsed, err := x509.ParseCertificate(c.Certificate[0])
		require.NoError(t, err)
		state.PeerCertificates = append(state.PeerCertificates, parsed)
	}
	return state
}

// ---- ClientVerifier ----

func TestClientVerifier(t *testing.T) {
	t.Parallel()
	authority, rogue := newTestCA(t, "cluster"), newTestCA(t, "rogue")
	verifier, err := NewClientVerifier(authority.pem, []string{stalwartID, "Other.Mail.svc"}, clock.Real{})
	require.NoError(t, err)

	cases := []struct {
		name    string
		state   *tls.ConnectionState
		outcome string
	}{
		{"no certificate", &tls.ConnectionState{}, relayNoCertificate},
		{"allowed SPIFFE identity", peer(t, authority.issue(t, leaf{uris: []string{stalwartID}})), relayAccepted},
		{"allowed DNS identity, any case", peer(t, authority.issue(t, leaf{dns: []string{"other.MAIL.svc"}})), relayAccepted},
		{"one allowed name among others", peer(t, authority.issue(t, leaf{dns: []string{"x.example", "other.mail.svc"}})), relayAccepted},
		{"wrong CA with an allowed identity", peer(t, rogue.issue(t, leaf{uris: []string{stalwartID}})), relayUntrustedCert},
		{"unlisted SPIFFE identity", peer(t, authority.issue(t, leaf{uris: []string{"spiffe://concord.test/ns/mail/sa/other"}})), relayIdentityNotListed},
		{"unlisted DNS identity", peer(t, authority.issue(t, leaf{dns: []string{"evil.example"}})), relayIdentityNotListed},
		{"SPIFFE ID in another trust domain", peer(t, authority.issue(t, leaf{uris: []string{"spiffe://evil.test/ns/mail/sa/stalwart"}})), relayIdentityNotListed},
		{"common name alone is no identity", peer(t, authority.issue(t, leaf{commonName: "other.mail.svc"})), relayIdentityNotListed},
		{"a server-only certificate", peer(t, authority.issue(t, leaf{uris: []string{stalwartID}, usages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})), relayUntrustedCert},
		{"expired certificate", peer(t, authority.issue(t, leaf{
			uris: []string{stalwartID}, notBefore: time.Now().Add(-48 * time.Hour), notAfter: time.Now().Add(-24 * time.Hour),
		})), relayUntrustedCert},
	}
	for _, tc := range cases {
		outcome, err := verifier.Verify(tc.state)
		assert.Equal(t, tc.outcome, outcome, tc.name)
		if tc.outcome == relayAccepted {
			require.NoError(t, err, tc.name)
			continue
		}
		var refused *rejection
		require.ErrorAs(t, err, &refused, tc.name)
		assert.Equal(t, tc.outcome, refused.outcome, tc.name)
		assert.NotContains(t, err.Error(), stalwartID, "the error never echoes identities")
	}
}

func TestClientVerifierUsesItsClock(t *testing.T) {
	t.Parallel()
	authority := newTestCA(t, "cluster")
	later := clock.NewManual(time.Now().Add(72 * time.Hour))
	verifier, err := NewClientVerifier(authority.pem, []string{stalwartID}, later)
	require.NoError(t, err)
	outcome, err := verifier.Verify(peer(t, authority.issue(t, leaf{uris: []string{stalwartID}})))
	require.Error(t, err)
	assert.Equal(t, relayUntrustedCert, outcome, "a certificate that expired by the verifier's clock is refused")
}

func TestClientVerifierAcceptsAnIntermediateChain(t *testing.T) {
	t.Parallel()
	root := newTestCA(t, "root")
	intermediateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "intermediate"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, root.cert, &intermediateKey.PublicKey, root.key)
	require.NoError(t, err)
	parsed, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	intermediate := &testCA{cert: parsed, key: intermediateKey}

	verifier, err := NewClientVerifier(root.pem, []string{stalwartID}, clock.Real{})
	require.NoError(t, err)
	chain := intermediate.issue(t, leaf{uris: []string{stalwartID}})
	outcome, err := verifier.Verify(peer(t, chain, tls.Certificate{Certificate: [][]byte{der}}))
	require.NoError(t, err)
	assert.Equal(t, relayAccepted, outcome)
}

func TestNewClientVerifierRejectsBadConfiguration(t *testing.T) {
	t.Parallel()
	authority := newTestCA(t, "cluster")
	cases := map[string]struct {
		pem        []byte
		identities []string
	}{
		"empty bundle":             {nil, []string{stalwartID}},
		"not a certificate":        {[]byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"), []string{stalwartID}},
		"no identity":              {authority.pem, nil},
		"blank identity":           {authority.pem, []string{" "}},
		"SPIFFE ID without a path": {authority.pem, []string{"spiffe://concord.test"}},
		"SPIFFE ID with a query":   {authority.pem, []string{"spiffe://concord.test/a?b=c"}},
		"SPIFFE ID with user info": {authority.pem, []string{"spiffe://user@concord.test/a"}},
		"wildcard DNS name":        {authority.pem, []string{"*.mail.svc"}},
		"empty DNS label":          {authority.pem, []string{"a..b"}},
		"hyphen-edged label":       {authority.pem, []string{"-a.svc"}},
		"invalid character":        {authority.pem, []string{"a_b.svc"}},
		"too long":                 {authority.pem, []string{strings.Repeat("a.", 130) + "a"}},
	}
	for name, tc := range cases {
		_, err := NewClientVerifier(tc.pem, tc.identities, nil)
		require.Error(t, err, name)
	}
	_, err := NewClientVerifier(authority.pem, []string{stalwartID, stalwartDNS}, nil)
	require.NoError(t, err)
}

func TestLoadClientVerifier(t *testing.T) {
	t.Parallel()
	authority := newTestCA(t, "cluster")
	path := filepath.Join(t.TempDir(), "authority.pem")
	require.NoError(t, os.WriteFile(path, authority.pem, 0o600))
	_, err := LoadClientVerifier(path, []string{stalwartID}, nil)
	require.NoError(t, err)
	_, err = LoadClientVerifier(filepath.Join(t.TempDir(), "missing.pem"), []string{stalwartID}, nil)
	require.Error(t, err)
}

// ---- relay listener, end to end ----

// relayCore is the fake MailboxRelayService.
type relayCore struct {
	corev1connect.UnimplementedMailboxRelayServiceHandler

	mu    sync.Mutex
	fn    func(env *corev1.RelayEnvelope, data []byte) (*corev1.RelayMessageResponse, error)
	token []string
	envs  []*corev1.RelayEnvelope
	data  [][]byte
}

func (f *relayCore) RelayMessage(_ context.Context, stream *connect.ClientStream[corev1.RelayMessageRequest]) (*connect.Response[corev1.RelayMessageResponse], error) {
	token, _ := authn.BearerToken(stream.RequestHeader())
	var env *corev1.RelayEnvelope
	var data []byte
	for stream.Receive() {
		switch frame := stream.Msg().GetFrame().(type) {
		case *corev1.RelayMessageRequest_Envelope:
			env = frame.Envelope
		case *corev1.RelayMessageRequest_Chunk:
			data = append(data, frame.Chunk...)
		}
	}
	f.mu.Lock()
	f.token, f.envs, f.data = append(f.token, token), append(f.envs, env), append(f.data, data)
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		resp, err := fn(env, data)
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(resp), nil
	}
	resp := &corev1.RelayMessageResponse{MessageId: "msg_relay1"}
	for _, rcpt := range env.GetRcptTo() {
		resp.Recipients = append(resp.Recipients, &corev1.RecipientResult{Email: rcpt, Status: corev1.RecipientStatus_RECIPIENT_STATUS_QUEUED})
	}
	return connect.NewResponse(resp), nil
}

func (f *relayCore) received() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.envs)
}

func startRelayCore(t *testing.T, core *relayCore) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewMailboxRelayServiceHandler(core))
	ts := httptest.NewUnstartedServer(mux)
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	ts.Config.Protocols = &protocols
	ts.Start()
	t.Cleanup(ts.Close)
	return ts.URL
}

// relayEnv is a running relay listener with the PKI it trusts.
type relayEnv struct {
	*harness
	core      *relayCore
	authority *testCA // issues the server certificate and the allowed clients
	rogue     *testCA // a CA the relay does not trust
	reader    *sdkmetric.ManualReader
	client    tls.Certificate // allowed: Stalwart's SPIFFE identity
	roots     *x509.CertPool
	address   string
}

// newRelayEnv starts a relay that allows the client identities (Stalwart's
// SPIFFE ID when none is given); mutate adjusts the server options.
func newRelayEnv(t *testing.T, mutate func(*Options), identities ...string) *relayEnv {
	t.Helper()
	if len(identities) == 0 {
		identities = []string{stalwartID}
	}
	authority := newTestCA(t, "cluster")
	serverCert := authority.issue(t, leaf{dns: []string{relayServerDNS}, usages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	verifier, err := NewClientVerifier(authority.pem, identities, clock.Real{})
	require.NoError(t, err)
	core := &relayCore{}
	coreURL := startRelayCore(t, core)
	reader := sdkmetric.NewManualReader()
	roots := x509.NewCertPool()
	roots.AddCert(authority.cert)
	env := &relayEnv{
		core: core, authority: authority, rogue: newTestCA(t, "rogue"), reader: reader, roots: roots,
		client: authority.issue(t, leaf{uris: []string{stalwartID}}),
	}
	env.harness = newHarness(t, func(opts *Options) {
		opts.Meter = sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
		opts.Relay = &RelayOptions{
			Addr:        "127.0.0.1:0",
			Certificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &serverCert, nil },
			Clients:     verifier,
			Messages:    corev1connect.NewMailboxRelayServiceClient(NewCoreHTTPClient(coreURL), coreURL),
			Token:       relayToken,
		}
		if mutate != nil {
			mutate(opts)
		}
	})
	env.address = env.addr(ListenerRelay)
	return env
}

func (e *relayEnv) clientConfig(certs ...tls.Certificate) *tls.Config {
	return &tls.Config{RootCAs: e.roots, ServerName: relayServerDNS, MinVersion: tls.VersionTLS13, Certificates: certs}
}

// dialRelay connects with cert and returns an SMTP client.
func (e *relayEnv) dialRelay(t *testing.T, certs ...tls.Certificate) *smtp.Client {
	t.Helper()
	c, err := smtp.DialTLS(e.address, e.clientConfig(certs...))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// handshakeRefused connects with certs and returns the error the client sees
// (with TLS 1.3 the client learns of the refusal on its first read).
func (e *relayEnv) handshakeRefused(t *testing.T, certs ...tls.Certificate) error {
	t.Helper()
	conn, err := dialTLS(t, e.address, e.clientConfig(certs...))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(waitTimeout)))
	_, err = conn.Read(make([]byte, 1))
	require.Error(t, err, "the relay must not greet a refused client")
	return err
}

const relayBody = "From: Ana <ana@acme.test>\r\nTo: bob@example.org\r\nSubject: hi\r\nMessage-ID: <r1@acme.test>\r\n\r\nHello Bob.\r\n"

func relaySend(t *testing.T, c *smtp.Client, to []string) (*smtp.DataResponse, error) {
	t.Helper()
	require.NoError(t, c.Mail("ana@acme.test", nil))
	for _, r := range to {
		require.NoError(t, c.Rcpt(r, nil))
	}
	w, err := c.Data()
	require.NoError(t, err)
	_, err = w.Write([]byte(relayBody))
	require.NoError(t, err)
	return w.CloseWithResponse()
}

func (e *relayEnv) counter(t *testing.T, name, outcome string) int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, e.reader.Collect(t.Context(), &collected))
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if m.Name != name || !ok {
				continue
			}
			for _, point := range sum.DataPoints {
				if value, found := point.Attributes.Value("outcome"); found && value.AsString() == outcome {
					return point.Value
				}
			}
		}
	}
	return 0
}

func TestRelayAcceptsAnAllowedClientAndForwardsTheMessage(t *testing.T) {
	t.Parallel()
	env := newRelayEnv(t, nil)
	c := env.dialRelay(t, env.client)

	assert.False(t, hasExtension(c, "AUTH"), "the relay offers no AUTH")
	assert.False(t, hasExtension(c, "STARTTLS"), "the relay is TLS from the first byte and offers no STARTTLS")
	assert.True(t, hasExtension(c, "SIZE"))

	resp, err := relaySend(t, c, []string{"bob@example.org", "eve@example.org"})
	require.NoError(t, err)
	assert.Contains(t, resp.StatusText, "msg_relay1")

	env.core.mu.Lock()
	defer env.core.mu.Unlock()
	require.Len(t, env.core.envs, 1)
	assert.Equal(t, relayToken, env.core.token[0], "the relay authenticates to the core with its service token")
	assert.Equal(t, "ana@acme.test", env.core.envs[0].GetMailFrom())
	assert.Equal(t, []string{"bob@example.org", "eve@example.org"}, env.core.envs[0].GetRcptTo())
	assert.Equal(t, "<r1@acme.test>", env.core.envs[0].GetIdempotencyKey(), "the Message-ID is the idempotency key")
	assert.Equal(t, relayBody, string(env.core.data[0]))
	assert.NotContains(t, env.logs.String(), relayToken)
	assert.NotContains(t, env.logs.String(), "ana@acme.test", "no addresses in logs")
	assert.EqualValues(t, 1, env.counter(t, "concord_smtp_relay_connections_total", relayAccepted))
	assert.EqualValues(t, 1, env.counter(t, "concord_smtp_relay_messages_total", "accepted"))
}

func hasExtension(c *smtp.Client, name string) bool {
	ok, _ := c.Extension(name)
	return ok
}

func TestRelayServesTheDNSIdentityToo(t *testing.T) {
	t.Parallel()
	env := newRelayEnv(t, nil, stalwartDNS)
	c := env.dialRelay(t, env.authority.issue(t, leaf{dns: []string{stalwartDNS}}))
	_, err := relaySend(t, c, []string{"bob@example.org"})
	require.NoError(t, err)
	require.Error(t, env.handshakeRefused(t, env.client), "the SPIFFE identity is not on this relay's list")
}

func TestRelayRefusesClientsInTheHandshake(t *testing.T) {
	t.Parallel()
	env := newRelayEnv(t, nil)
	cases := []struct {
		name    string
		certs   []tls.Certificate
		outcome string
	}{
		{"no certificate", nil, relayNoCertificate},
		{"certificate of another CA", []tls.Certificate{env.rogue.issue(t, leaf{uris: []string{stalwartID}})}, relayUntrustedCert},
		{"unlisted identity", []tls.Certificate{env.authority.issue(t, leaf{uris: []string{"spiffe://concord.test/ns/mail/sa/other"}})}, relayIdentityNotListed},
	}
	for _, tc := range cases {
		err := env.handshakeRefused(t, tc.certs...)
		require.Error(t, err, tc.name)
		assert.Eventually(t, func() bool { return env.counter(t, "concord_smtp_relay_connections_total", tc.outcome) >= 1 }, waitTimeout, 10*time.Millisecond, tc.name)
	}
	assert.Zero(t, env.core.received(), "a refused client never reaches the core")
	assert.Zero(t, env.counter(t, "concord_smtp_relay_connections_total", relayAccepted))
}

func TestRelayRefusesPlaintextAndOldTLS(t *testing.T) {
	t.Parallel()
	env := newRelayEnv(t, nil)

	conn, err := dialTCP(t, env.address)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(waitTimeout)))
	_, err = conn.Write([]byte("EHLO plain.test\r\n"))
	require.NoError(t, err)
	reply, _ := io.ReadAll(conn)
	assert.NotContains(t, string(reply), "220", "no SMTP greeting without TLS")
	assert.NotContains(t, string(reply), "250")

	cfg := env.clientConfig(env.client)
	cfg.MinVersion, cfg.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
	_, err = dialTLS(t, env.address, cfg)
	require.Error(t, err, "TLS 1.2 is refused")
	assert.Zero(t, env.core.received())
}

func TestRelayHasNoAuth(t *testing.T) {
	t.Parallel()
	env := newRelayEnv(t, nil)
	conn, err := dialTLS(t, env.address, env.clientConfig(env.client))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(waitTimeout)))
	raw := &rawClient{conn: conn, tp: textproto.NewConn(conn)}
	code, _ := raw.read(t)
	require.Equal(t, 220, code)
	code, _ = raw.cmd(t, "EHLO stalwart.test")
	require.Equal(t, 250, code)
	code, _ = raw.cmd(t, "AUTH PLAIN AGFuYQBzZWNyZXQ=")
	assert.Equal(t, 504, code, "AUTH is not supported on the relay")
}

func TestRelayAppliesTheSessionLimits(t *testing.T) {
	t.Parallel()
	env := newRelayEnv(t, func(opts *Options) { opts.MaxRecipients = 2 })

	t.Run("bare LF", func(t *testing.T) {
		t.Parallel()
		// A client library would normalize the line endings: speak raw SMTP.
		conn, err := dialTLS(t, env.address, env.clientConfig(env.client))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetDeadline(time.Now().Add(waitTimeout)))
		raw := &rawClient{conn: conn, tp: textproto.NewConn(conn)}
		code, _ := raw.read(t)
		require.Equal(t, 220, code)
		for _, line := range []string{"EHLO stalwart.test", "MAIL FROM:<ana@acme.test>", "RCPT TO:<bob@example.org>"} {
			code, _ = raw.cmd(t, line)
			require.Equal(t, 250, code)
		}
		code, _ = raw.cmd(t, "DATA")
		require.Equal(t, 354, code)
		raw.write(t, []byte("From: a@acme.test\nSubject: x\n\nbody\n\r\n.\r\n"))
		code, text := raw.read(t)
		assert.Equal(t, 550, code)
		assert.Contains(t, text, "5.6.0")
	})
	t.Run("too many recipients", func(t *testing.T) {
		t.Parallel()
		c := env.dialRelay(t, env.client)
		require.NoError(t, c.Mail("ana@acme.test", nil))
		require.NoError(t, c.Rcpt("a@example.org", nil))
		require.NoError(t, c.Rcpt("b@example.org", nil))
		serr := smtpErr(t, c.Rcpt("c@example.org", nil))
		assert.Equal(t, 452, serr.Code)
	})
	t.Run("null sender", func(t *testing.T) {
		t.Parallel()
		c := env.dialRelay(t, env.client)
		serr := smtpErr(t, c.Mail("", nil))
		assert.Equal(t, 550, serr.Code)
	})
	t.Run("message size", func(t *testing.T) {
		t.Parallel()
		small := newRelayEnv(t, func(opts *Options) { opts.MaxMessageBytes = 1 << 10 })
		c := small.dialRelay(t, small.client)
		body := relayBody + string(make([]byte, 2<<10))
		require.NoError(t, c.Mail("ana@acme.test", nil))
		require.NoError(t, c.Rcpt("bob@example.org", nil))
		w, err := c.Data()
		require.NoError(t, err)
		_, _ = w.Write([]byte(body))
		_, err = w.CloseWithResponse()
		require.Error(t, err)
		assert.Zero(t, small.core.received(), "an oversized message never reaches the core")
	})
}

func TestRelayCoreRefusalsBecomeReplies(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		code int
	}{
		{"From not allowed for the mailbox", reason.Errorf(reason.DomainNotAligned, "no"), 550},
		{"unknown mailbox", reason.Errorf(reason.UnauthorizedScope, "no"), 550},
		{"suspended organization", reason.Errorf(reason.SendingPaused, "no"), 452},
		{"policy: domain not verified", reason.Errorf(reason.DomainNotVerified, "no"), 550},
		{"core unavailable", reason.Errorf(reason.Unavailable, "no"), 451},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newRelayEnv(t, nil)
			env.core.fn = func(*corev1.RelayEnvelope, []byte) (*corev1.RelayMessageResponse, error) { return nil, tc.err }
			c := env.dialRelay(t, env.client)
			_, err := relaySend(t, c, []string{"bob@example.org"})
			assert.Equal(t, tc.code, smtpErr(t, err).Code)
			want := "rejected"
			if tc.code/100 == 4 {
				want = "deferred"
			}
			assert.EqualValues(t, 1, env.counter(t, "concord_smtp_relay_messages_total", want))
		})
	}
}

func TestRelayAnswersTemporarilyWhenTheCoreIsUnreachable(t *testing.T) {
	t.Parallel()
	deadURL := testnet.DeadURL(t)
	env := newRelayEnv(t, func(opts *Options) {
		opts.Relay.Messages = corev1connect.NewMailboxRelayServiceClient(NewCoreHTTPClient(deadURL), deadURL)
	})
	c := env.dialRelay(t, env.client)
	_, err := relaySend(t, c, []string{"bob@example.org"})
	assert.Equal(t, 451, smtpErr(t, err).Code, "the client queues and retries")
}

func TestRelayHasItsOwnConnectionBudget(t *testing.T) {
	t.Parallel()
	env := newRelayEnv(t, func(opts *Options) {
		opts.MaxConnections = 1
		opts.Relay.MaxConnections = 2
	})
	// Fill the public budget: the relay must still accept its client.
	public := env.dialTLS(t)
	require.NoError(t, public.Noop())
	relay := env.dialRelay(t, env.client)
	require.NoError(t, relay.Noop())
}

func TestRelayShutdownDrainsItsConnections(t *testing.T) {
	t.Parallel()
	env := newRelayEnv(t, nil)
	c := env.dialRelay(t, env.client)
	require.NoError(t, c.Noop())
	ctx, cancel := context.WithTimeout(t.Context(), waitTimeout)
	defer cancel()
	require.NoError(t, env.srv.Shutdown(ctx))
	require.Error(t, c.Noop(), "the idle relay connection is closed by the drain")
}

func TestRelayIsDisabledByDefault(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	assert.Nil(t, h.srv.Addr(ListenerRelay))
}

func TestRelayOptionsAreValidated(t *testing.T) {
	t.Parallel()
	valid := func() *RelayOptions {
		verifier, err := NewClientVerifier(newTestCA(t, "c").pem, []string{stalwartDNS}, nil)
		require.NoError(t, err)
		return &RelayOptions{
			Addr: ":2525", Certificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return nil, errors.New("unused") },
			Clients: verifier, Messages: corev1connect.NewMailboxRelayServiceClient(http.DefaultClient, "http://core.test"), Token: relayToken, // shared-transport-ok: the client is only constructed, never dials
		}
	}
	for name, mutate := range map[string]func(*RelayOptions){
		"address":     func(o *RelayOptions) { o.Addr = "" },
		"certificate": func(o *RelayOptions) { o.Certificate = nil },
		"clients":     func(o *RelayOptions) { o.Clients = nil },
		"core client": func(o *RelayOptions) { o.Messages = nil },
		"token":       func(o *RelayOptions) { o.Token = "" },
	} {
		relay := valid()
		mutate(relay)
		_, err := New(Options{
			Hostname: "smtp.test", SubmissionAddr: "127.0.0.1:0", TLSConfig: testTLSConfig(t),
			Credentials: corev1connect.NewCredentialServiceClient(http.DefaultClient, "http://core.test"), // shared-transport-ok: the client is only constructed, never dials
			Messages:    corev1connect.NewMessageServiceClient(http.DefaultClient, "http://core.test"),    // shared-transport-ok: the client is only constructed, never dials
			Relay:       relay,
		})
		require.ErrorIs(t, err, ErrConfig, name)
	}
}

// ---- configuration ----

func relayConfig(t *testing.T) Config {
	t.Helper()
	dir := t.TempDir()
	caPath := filepath.Join(dir, "authority.pem")
	require.NoError(t, os.WriteFile(caPath, newTestCA(t, "cluster").pem, 0o600))
	return Config{
		Base: config.Base{Env: config.EnvDev}, CoreURL: "http://core:8080", Hostname: "smtp.test",
		SubmissionAddr: ":587", SMTPSAddr: ":465", MaxMessageBytes: 1 << 20, MaxConnections: 10, MaxConnsPerIP: 5, MaxConnsPerKey: 5,
		TLSReloadInterval: time.Second, AuthDeadline: time.Second, IdleTimeout: time.Second, DataTimeout: time.Second,
		ProxyHeaderTimeout: time.Second, RelayMaxConnections: 10,
		RelayAddr: ":2525", RelayClientCAFile: caPath, RelayAllowedClients: []string{stalwartID}, RelayToken: relayToken,
	}
}

func TestRelayConfigValidation(t *testing.T) {
	t.Parallel()
	valid := relayConfig(t)
	require.NoError(t, valid.Validate())

	invalid := map[string]func(*Config){
		"bad address":              func(c *Config) { c.RelayAddr = "2525" },
		"no CA":                    func(c *Config) { c.RelayClientCAFile = "" },
		"no allowed clients":       func(c *Config) { c.RelayAllowedClients = nil },
		"short token":              func(c *Config) { c.RelayToken = "short" },
		"no token":                 func(c *Config) { c.RelayToken = "" },
		"cert without key":         func(c *Config) { c.RelayTLSCertFile = "relay.pem" },
		"no cert outside dev":      func(c *Config) { c.Env = config.EnvProd },
		"connections out of range": func(c *Config) { c.RelayMaxConnections = 0 },
		"variable without address": func(c *Config) { *c = relayConfig(t); c.RelayAddr = "" },
	}
	for name, mutate := range invalid {
		cfg := relayConfig(t)
		mutate(&cfg)
		// Outside dev the public listener needs a certificate too.
		if cfg.Env != config.EnvDev {
			cfg.TLSCertFile, cfg.TLSKeyFile = "smtp.pem", "smtp.key"
		}
		require.Error(t, cfg.Validate(), name)
	}

	off := relayConfig(t)
	off.RelayAddr, off.RelayClientCAFile, off.RelayAllowedClients, off.RelayToken = "", "", nil, ""
	require.NoError(t, off.Validate(), "the relay is off when none of its variables is set")
}

func TestRelayOptionsFromConfig(t *testing.T) {
	t.Parallel()
	cfg := relayConfig(t)
	tlsCfg, err := cfg.TLSConfig(clock.Real{}, nil)
	require.NoError(t, err)
	relayClient := corev1connect.NewMailboxRelayServiceClient(http.DefaultClient, "http://core.test") // shared-transport-ok: the client is only constructed, never dials

	opts, err := cfg.RelayOptions(nil, nil, tlsCfg, relayClient)
	require.NoError(t, err)
	assert.Equal(t, ":2525", opts.Addr)
	assert.Equal(t, relayToken, opts.Token)
	assert.NotNil(t, opts.Certificate, "dev without relay files uses the listener certificate")

	cfg.RelayAddr = ""
	opts, err = cfg.RelayOptions(nil, nil, tlsCfg, relayClient)
	require.NoError(t, err)
	assert.Nil(t, opts, "no relay without an address")

	cfg = relayConfig(t)
	cfg.RelayClientCAFile = filepath.Join(t.TempDir(), "missing.pem")
	_, err = cfg.RelayOptions(nil, nil, tlsCfg, relayClient)
	require.Error(t, err)

	cfg = relayConfig(t)
	cfg.RelayTLSCertFile, cfg.RelayTLSKeyFile = filepath.Join(t.TempDir(), "x.pem"), filepath.Join(t.TempDir(), "x.key")
	_, err = cfg.RelayOptions(nil, nil, tlsCfg, relayClient)
	require.Error(t, err, "a missing relay certificate fails at start")

	authority := newTestCA(t, "cluster")
	certPEM, keyPEM := writeKeyPair(t, authority.issue(t, leaf{dns: []string{relayServerDNS}, usages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}))
	cfg = relayConfig(t)
	cfg.RelayTLSCertFile, cfg.RelayTLSKeyFile = certPEM, keyPEM
	opts, err = cfg.RelayOptions(nil, nil, tlsCfg, relayClient)
	require.NoError(t, err)
	served, err := opts.Certificate(nil)
	require.NoError(t, err)
	assert.NotNil(t, served)
}

func writeKeyPair(t *testing.T, cert tls.Certificate) (certFile, keyFile string) {
	t.Helper()
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0o600))
	keyDER, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))
	return certFile, keyFile
}

// dialTLS connects to address with cfg; the error is the handshake's.
func dialTLS(t *testing.T, address string, cfg *tls.Config) (net.Conn, error) {
	t.Helper()
	dialer := tls.Dialer{Config: cfg}
	return dialer.DialContext(t.Context(), "tcp", address)
}

func dialTCP(t *testing.T, address string) (net.Conn, error) {
	t.Helper()
	var dialer net.Dialer
	return dialer.DialContext(t.Context(), "tcp", address)
}
