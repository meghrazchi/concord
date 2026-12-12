package edgecert_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/edgecert"
	"github.com/meghrazchi/concord/internal/edgecert/acmeissuer"
	"github.com/meghrazchi/concord/internal/edgecert/acmetest"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

func TestChallengeAnswersOnlyForAuthorizedHostsAndValidTokens(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore(host))
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("app")) })
	handler := rig.manager.Challenge(next)

	get := func(method, target, hostHeader string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), method, "/", http.NoBody)
		req.URL.Path = target // arbitrary bytes, as a hostile client sends them
		req.Host = hostHeader
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	ok := get(http.MethodGet, edgecert.ChallengePrefix+"tok-1_A", host)
	assert.Equal(t, http.StatusOK, ok.Code)
	assert.Equal(t, "tok-1_A.thumb", ok.Body.String())
	assert.Equal(t, "no-store", ok.Header().Get("Cache-Control"))

	assert.Equal(t, http.StatusOK, get(http.MethodGet, edgecert.ChallengePrefix+"tok", strings.ToUpper(host)+":80").Code, "Host is normalized")
	assert.Equal(t, http.StatusNotFound, get(http.MethodGet, edgecert.ChallengePrefix+"tok", "victim.example").Code, "a foreign host gets no answer")
	assert.Equal(t, http.StatusNotFound, get(http.MethodPost, edgecert.ChallengePrefix+"tok", host).Code)
	for _, token := range []string{"", "a/b", "a b", "../x", strings.Repeat("a", 129), "a.b", "t%00"} {
		assert.Equal(t, http.StatusNotFound, get(http.MethodGet, edgecert.ChallengePrefix+token, host).Code, "token %q", token)
	}
	assert.Equal(t, "app", get(http.MethodGet, "/other", host).Body.String(), "everything else goes to the application")
}

type brokenKeyAuthorizer struct{ fakeIssuer }

func (*brokenKeyAuthorizer) KeyAuthorization(string) (string, error) { return "", errBoom }

func TestChallengeFailsClosedWhenTheAnswerCannotBeComputed(t *testing.T) {
	t.Parallel()
	clk := clock.NewManual(epoch)
	manager, err := edgecert.New(edgecert.Deps{
		Core: newFakeCore(host), Issuer: &brokenKeyAuthorizer{}, Clock: clk, Logger: slog.New(slog.DiscardHandler),
	})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, edgecert.ChallengePrefix+"tok", http.NoBody)
	req.Host = host
	rec := httptest.NewRecorder()
	manager.Challenge(http.NotFoundHandler()).ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

// edgeWorld is a manager over the real ACME driver and the fake ACME server,
// with its TLS listener running.
type edgeWorld struct {
	manager *edgecert.Manager
	acme    *acmetest.Server
	core    *fakeCore
	addr    string
}

func newEdgeWorld(t *testing.T, proxy bool, allowed ...string) *edgeWorld {
	t.Helper()
	acme := acmetest.New(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	issuer, err := acmeissuer.New(acmeissuer.Config{DirectoryURL: acme.URL, AccountKey: key, HTTPClient: acme.Client()})
	require.NoError(t, err)
	core := newFakeCore(allowed...)
	manager, err := edgecert.New(edgecert.Deps{Core: core, Issuer: issuer, Clock: clock.Real{}, Logger: slog.New(slog.DiscardHandler)})
	require.NoError(t, err)

	// The HTTP-01 check reaches the challenge handler the way the CA would:
	// a request to the host's address with the customer's Host header.
	challenge := httptest.NewServer(manager.Challenge(http.NotFoundHandler()))
	t.Cleanup(challenge.Close)
	acme.CheckChallenge = func(challengeHost, token string) bool {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, challenge.URL+edgecert.ChallengePrefix+token, http.NoBody)
		if err != nil {
			return false
		}
		req.Host = challengeHost
		res, err := challenge.Client().Do(req)
		if err != nil {
			return false
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode == http.StatusOK && strings.HasPrefix(string(body), token+".")
	}

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	if proxy {
		listener = edgecert.ProxyListener(listener)
	}
	ctx, cancel := context.WithCancel(t.Context())
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("hello " + r.RemoteAddr)) })
	done := make(chan error, 1)
	go func() { done <- manager.Serve(ctx, listener, app, time.Second) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	return &edgeWorld{manager: manager, acme: acme, core: core, addr: listener.Addr().String()}
}

func (w *edgeWorld) dial(serverName string) (*tls.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dialer := &tls.Dialer{Config: &tls.Config{ServerName: serverName, RootCAs: w.acme.Roots, MinVersion: tls.VersionTLS12}}
	conn, err := dialer.DialContext(ctx, "tcp", w.addr)
	if err != nil {
		return nil, err
	}
	tlsConn, _ := conn.(*tls.Conn)
	return tlsConn, nil
}

func TestOnDemandTLSAgainstTheACMEServer(t *testing.T) {
	t.Parallel()
	world := newEdgeWorld(t, false, host)

	conn, err := world.dial(host)
	require.NoError(t, err)
	state := conn.ConnectionState()
	require.NoError(t, conn.Close())
	assert.Equal(t, []string{host}, state.PeerCertificates[0].DNSNames)
	assert.Equal(t, 1, world.acme.Issued())
	assert.Equal(t, []string{host}, world.acme.Hosts())
	assert.Contains(t, world.core.completed, host, "the certificate went to the core")

	conn, err = world.dial(host)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	assert.Equal(t, 1, world.acme.Issued(), "the second handshake is served from the cache")

	_, err = world.dial("victim.example")
	require.Error(t, err, "a host the core does not allow gets no certificate")
	assert.Equal(t, []string{host}, world.acme.Hosts(), "and no order is placed for it")
}

func TestServedHTTPSRequestsAreAnsweredByTheApplication(t *testing.T) {
	t.Parallel()
	world := newEdgeWorld(t, false, host)
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: world.acme.Roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, world.addr)
		},
	}, Timeout: 10 * time.Second}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+host+"/anything", http.NoBody)
	require.NoError(t, err)
	res, err := client.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	assert.Equal(t, http.StatusOK, res.StatusCode)
	assert.True(t, strings.HasPrefix(string(body), "hello "))
}

func proxyV2Header(srcIP net.IP, srcPort uint16, family byte) []byte {
	header := append([]byte("\r\n\r\n\x00\r\nQUIT\n"), 0x21, family)
	var addrs []byte
	switch family {
	case 0x11:
		addrs = append(append(srcIP.To4(), 10, 0, 0, 1), byte(srcPort>>8), byte(srcPort), 0x01, 0xbb)
	default:
		addrs = append(append(append([]byte(srcIP.To16()), net.ParseIP("fd00::1").To16()...), byte(srcPort>>8), byte(srcPort)), 0x01, 0xbb)
	}
	header = append(header, byte(len(addrs)>>8), byte(len(addrs)))
	return append(header, addrs...)
}

func TestProxyProtocolCarriesTheClientAddress(t *testing.T) {
	t.Parallel()
	world := newEdgeWorld(t, true, host)
	for name, header := range map[string][]byte{
		"ipv4": proxyV2Header(net.ParseIP("203.0.113.9"), 40000, 0x11),
		"ipv6": proxyV2Header(net.ParseIP("2001:db8::9"), 40001, 0x21),
	} {
		raw, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", world.addr)
		require.NoError(t, err, name)
		_, err = raw.Write(header)
		require.NoError(t, err, name)
		conn := tls.Client(raw, &tls.Config{ServerName: host, RootCAs: world.acme.Roots, MinVersion: tls.VersionTLS12})
		_, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: " + host + "\r\nConnection: close\r\n\r\n"))
		require.NoError(t, err, name)
		reply, _ := io.ReadAll(conn)
		_ = conn.Close()
		want := map[string]string{"ipv4": "203.0.113.9:40000", "ipv6": "[2001:db8::9]:40001"}[name]
		assert.Contains(t, string(reply), "hello "+want, name)
	}
}

func TestProxyListenerRefusesConnectionsWithoutAValidHeader(t *testing.T) {
	t.Parallel()
	world := newEdgeWorld(t, true, host)
	_, err := world.dial(host) // a direct TLS client sends no PROXY header
	require.Error(t, err)

	good := proxyV2Header(net.ParseIP("203.0.113.9"), 1, 0x11)
	cases := map[string][]byte{
		"bad signature":    append([]byte("GET / HTTP/1.1\r\n\r\n"), good...),
		"short":            good[:10],
		"wrong version":    append(append(append([]byte{}, good[:12]...), 0x11), good[13:]...),
		"unknown family":   append(append(append([]byte{}, good[:13]...), 0x31), good[14:]...),
		"truncated body":   good[:len(good)-3],
		"short addresses":  append(append(append([]byte{}, good[:14]...), 0x00, 0x04), 1, 2, 3, 4),
		"oversized length": append(append([]byte{}, good[:14]...), 0xff, 0xff),
	}
	for name, header := range cases {
		raw, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", world.addr)
		require.NoError(t, err, name)
		_, _ = raw.Write(header)
		require.NoError(t, raw.(*net.TCPConn).CloseWrite(), name)
		_ = raw.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, _ := raw.Read(make([]byte, 16))
		assert.Zero(t, n, "%s: the server sends nothing", name)
		_ = raw.Close()
	}
}

func TestProxyLocalCommandKeepsTheProxyAddress(t *testing.T) {
	t.Parallel()
	world := newEdgeWorld(t, true, host)
	raw, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", world.addr)
	require.NoError(t, err)
	header := append([]byte("\r\n\r\n\x00\r\nQUIT\n"), 0x20, 0x00, 0x00, 0x00) // LOCAL, no addresses
	_, err = raw.Write(header)
	require.NoError(t, err)
	conn := tls.Client(raw, &tls.Config{ServerName: host, RootCAs: world.acme.Roots, MinVersion: tls.VersionTLS12})
	require.NoError(t, conn.HandshakeContext(context.Background()))
	_, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: " + host + "\r\nConnection: close\r\n\r\n"))
	require.NoError(t, err)
	reply, _ := io.ReadAll(conn)
	_ = conn.Close()
	assert.Contains(t, string(reply), "hello 127.0.0.1:")
}

func TestServeStopsWhenItsContextEnds(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore(host))
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rig.manager.Serve(ctx, listener, http.NotFoundHandler(), time.Second) }()
	cancel()
	require.NoError(t, <-done)

	closed, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	require.Error(t, rig.manager.Serve(t.Context(), closed, http.NotFoundHandler(), time.Second), "a dead listener is an error")
}

func TestTLSConfigRefusesOldProtocols(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore(host))
	cfg := rig.manager.TLSConfig()
	assert.GreaterOrEqual(t, int(cfg.MinVersion), tls.VersionTLS12)
	assert.NotNil(t, cfg.GetCertificate)
	assert.True(t, bytes.Contains([]byte(strings.Join(cfg.NextProtos, ",")), []byte("http/1.1")))
}

// acceptSignal tells the test that the server accepted its first connection:
// accepted is closed then, so the signal cannot be dropped.
type acceptSignal struct {
	net.Listener
	accepted  chan struct{}
	firstOnce sync.Once
}

func (l *acceptSignal) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.firstOnce.Do(func() { close(l.accepted) })
	}
	return conn, err
}

func TestServeReportsAConnectionThatOutlivesTheGracePeriod(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore(host))
	inner, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	listener := &acceptSignal{Listener: inner, accepted: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- rig.manager.Serve(ctx, listener, http.NotFoundHandler(), time.Millisecond) }()

	raw, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", inner.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	<-listener.accepted // the server now holds a connection that never finishes its handshake
	cancel()
	require.ErrorContains(t, <-done, "shutdown")
}
